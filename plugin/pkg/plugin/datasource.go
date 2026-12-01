package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/backend/instancemgmt"
	"github.com/grafana/grafana-plugin-sdk-go/data"
	jsoniter "github.com/json-iterator/go"
)

const (
	// maxSeries is the per-request series limit enforced by the Timestral service.
	maxSeries = 16
	// minimumContext is the smallest number of step slots a gridded series may have.
	minimumContext = 64
	// minimumFinite is the smallest number of finite observations a gridded series needs.
	minimumFinite = 48
	// defaultGrafanaURL is the fallback for resolveGrafanaURL when neither the
	// datasource setting nor the app URL from the request context is available.
	defaultGrafanaURL = "http://localhost:3000"
	// nameSeparator joins frame names and field-name prefixes in multi-series output.
	nameSeparator = " \u00B7 "
)

// queryDefaults mirrors plugin/src/types.ts queryDefaults; mergeModel applies them to
// every query before the query model's own values.
var queryDefaults = model{
	HistoryHours:     168,
	StepSeconds:      300,
	PredictionLength: 72,
	Backtest:         true,
	BacktestLength:   72,
	Mode:             "forecast",
	Quantile:         "all",
}

// model is a Timestral query after queryDefaults are merged in (plugin/src/types.ts
// TimestralQuery).
type model struct {
	// RefID identifies the query within the Grafana request and on output frames.
	RefID string
	// SourceDatasourceUID is the UID of the datasource the source query runs against.
	SourceDatasourceUID string
	// SourceQuery is the raw JSON model of the source datasource's own query,
	// forwarded to /api/ds/query untouched.
	SourceQuery json.RawMessage
	// HistoryHours is the history length fetched from the source, in hours.
	HistoryHours float64
	// StepSeconds is the sample interval; the window end and the series grid align to it.
	StepSeconds int64
	// PredictionLength is the number of future steps the service forecasts.
	PredictionLength int64
	// Backtest requests holdout validation from the service.
	Backtest bool
	// BacktestLength is the number of trailing steps held out for validation.
	BacktestLength int64
	// Mode selects the output shape: "forecast", "summary" or "backtest".
	Mode string
	// Min is the physical lower bound passed to the service; nil omits it.
	Min *float64
	// Max is the physical upper bound passed to the service; nil omits it.
	Max *float64
	// Unit overrides the per-series unit on output fields; empty falls back to the
	// source field's unit.
	Unit string
	// SeriesLabel overrides the display name of every extracted series.
	SeriesLabel string
	// Quantile selects the forecast output: "all" or one of "p10", "p50", "p90".
	Quantile string
}

// rawModel decodes the query's JSON model with pointer fields so absent keys stay nil
// and the queryDefaults values survive mergeModel.
type rawModel struct {
	// SourceDatasourceUID maps to the query model's sourceDatasourceUid.
	SourceDatasourceUID *string `json:"sourceDatasourceUid"`
	// SourceQuery maps to the query model's sourceQuery.
	SourceQuery json.RawMessage `json:"sourceQuery"`
	// HistoryHours maps to the query model's historyHours.
	HistoryHours *float64 `json:"historyHours"`
	// StepSeconds maps to the query model's stepSeconds.
	StepSeconds *int64 `json:"stepSeconds"`
	// PredictionLength maps to the query model's predictionLength.
	PredictionLength *int64 `json:"predictionLength"`
	// Backtest maps to the query model's backtest.
	Backtest *bool `json:"backtest"`
	// BacktestLength maps to the query model's backtestLength.
	BacktestLength *int64 `json:"backtestLength"`
	// Mode maps to the query model's mode.
	Mode *string `json:"mode"`
	// Min maps to the query model's min.
	Min *float64 `json:"min"`
	// Max maps to the query model's max.
	Max *float64 `json:"max"`
	// Unit maps to the query model's unit.
	Unit *string `json:"unit"`
	// SeriesLabel maps to the query model's seriesLabel.
	SeriesLabel *string `json:"seriesLabel"`
	// Quantile maps to the query model's quantile.
	Quantile *string `json:"quantile"`
}

// mergeModel overlays the query's JSON model onto queryDefaults and returns the merged
// model; fields absent from the JSON keep their defaults.
func mergeModel(q backend.DataQuery) (model, error) {
	m := queryDefaults
	m.RefID = q.RefID
	var raw rawModel
	if len(q.JSON) > 0 {
		if err := json.Unmarshal(q.JSON, &raw); err != nil {
			return m, fmt.Errorf("parse query model: %w", err)
		}
	}
	if raw.SourceDatasourceUID != nil {
		m.SourceDatasourceUID = *raw.SourceDatasourceUID
	}
	if raw.SourceQuery != nil {
		m.SourceQuery = raw.SourceQuery
	}
	if raw.HistoryHours != nil {
		m.HistoryHours = *raw.HistoryHours
	}
	if raw.StepSeconds != nil {
		m.StepSeconds = *raw.StepSeconds
	}
	if raw.PredictionLength != nil {
		m.PredictionLength = *raw.PredictionLength
	}
	if raw.Backtest != nil {
		m.Backtest = *raw.Backtest
	}
	if raw.BacktestLength != nil {
		m.BacktestLength = *raw.BacktestLength
	}
	if raw.Mode != nil {
		m.Mode = *raw.Mode
	}
	if raw.Min != nil {
		m.Min = raw.Min
	}
	if raw.Max != nil {
		m.Max = raw.Max
	}
	if raw.Unit != nil {
		m.Unit = *raw.Unit
	}
	if raw.SeriesLabel != nil {
		m.SeriesLabel = *raw.SeriesLabel
	}
	if raw.Quantile != nil {
		m.Quantile = *raw.Quantile
	}
	return m, nil
}

// resolveWindow aligns the end to the step grid and sizes the history window from it,
// matching plugin/src/datasource.ts queryTarget: end is min(now, range end) in seconds
// floored to a step multiple; start is end minus floor(historyHours*3600/step) steps,
// so the window length is a whole number of steps.
func resolveWindow(nowMs, toMs, step int64, historyHours float64) (start, end int64) {
	end = (min(nowMs, toMs) / 1000 / step) * step
	slots := int64(math.Floor(historyHours * 3600 / float64(step)))
	return end - slots*step, end
}

// TimestralDatasource serves queries for one configured datasource instance. It holds
// only the instance settings and the HTTP client; the Timestral service owns caching
// and admission control.
type TimestralDatasource struct {
	// serviceURL is the base URL of the Timestral inference service (jsonData.serviceUrl).
	serviceURL string
	// grafanaURL overrides the Grafana base URL used for /api/ds/query
	// (jsonData.grafanaUrl); the reliable setting when Grafana sits behind a proxy.
	grafanaURL string
	// apiToken is the optional Bearer token for the Timestral service
	// (secureJsonData.apiToken); empty means the deployment accepts tokenless requests.
	apiToken string
	// grafanaSAToken authenticates the backend to Grafana's /api/ds/query and /api/org
	// endpoints (secureJsonData.grafanaSaToken).
	grafanaSAToken string
	// httpClient executes all outbound requests; cancellation comes from the
	// request context.
	httpClient *http.Client
}

// NewTimestralDatasource builds the per-instance datasource from the datasource
// settings. Trailing slashes are trimmed from both URLs so path concatenation cannot
// produce double slashes. A missing service URL or token is not an error here; guard
// and CheckHealth report it with actionable messages instead.
func NewTimestralDatasource(_ context.Context, settings backend.DataSourceInstanceSettings) (instancemgmt.Instance, error) {
	var jsonData struct {
		ServiceURL string `json:"serviceUrl"`
		GrafanaURL string `json:"grafanaUrl"`
	}
	if len(settings.JSONData) > 0 {
		if err := json.Unmarshal(settings.JSONData, &jsonData); err != nil {
			return nil, fmt.Errorf("parse datasource settings: %w", err)
		}
	}
	return &TimestralDatasource{
		serviceURL:     strings.TrimSuffix(jsonData.ServiceURL, "/"),
		grafanaURL:     strings.TrimSuffix(jsonData.GrafanaURL, "/"),
		apiToken:       settings.DecryptedSecureJSONData["apiToken"],
		grafanaSAToken: settings.DecryptedSecureJSONData["grafanaSaToken"],
		httpClient:     &http.Client{},
	}, nil
}

// Dispose implements instancemgmt.Instance; the datasource holds no resources to release.
func (d *TimestralDatasource) Dispose() {}

// QueryData answers every query in the request independently: one failed query is a
// query error and the remaining queries still return their frames.
func (d *TimestralDatasource) QueryData(ctx context.Context, req *backend.QueryDataRequest) (*backend.QueryDataResponse, error) {
	res := backend.NewQueryDataResponse()
	for _, q := range req.Queries {
		res.Responses[q.RefID] = d.query(ctx, req, q)
	}
	return res, nil
}

// query runs one query end to end: merge defaults, guard the configuration, resolve
// the window, fetch source frames, extract series, call the service, and build the
// result frames. Every failure becomes backend.DataResponse.Error; errors are never
// rendered as empty frames because Grafana alerting reads empty frames as NoData.
func (d *TimestralDatasource) query(ctx context.Context, req *backend.QueryDataRequest, q backend.DataQuery) backend.DataResponse {
	m, err := mergeModel(q)
	if err != nil {
		return backend.DataResponse{Error: err}
	}
	// A step below 1 also divides by zero in the window math.
	if m.StepSeconds < 1 {
		return backend.DataResponse{Error: errors.New("Sample interval must be an integer from 1 to 86,400 seconds.")}
	}
	ownUID := ""
	if req.PluginContext.DataSourceInstanceSettings != nil {
		ownUID = req.PluginContext.DataSourceInstanceSettings.UID
	}
	if err := d.guard(m, ownUID); err != nil {
		return backend.DataResponse{Error: err}
	}
	start, end := resolveWindow(time.Now().UnixMilli(), q.TimeRange.To.UnixMilli(), m.StepSeconds, m.HistoryHours)
	frames, err := d.fetchSourceFrames(ctx, &m, start, end)
	if err != nil {
		return backend.DataResponse{Error: err}
	}
	extracted, err := extractSeries(frames, &m, m.StepSeconds, start, end)
	if err != nil {
		return backend.DataResponse{Error: err}
	}
	forecast, err := d.forecast(ctx, &m, extracted.series)
	if err != nil {
		return backend.DataResponse{Error: err}
	}
	return backend.DataResponse{Frames: resultFrames(forecast, &m, extracted, q.TimeRange.From.UnixMilli())}
}

// guard rejects configurations that cannot produce a forecast, using the same messages
// as the frontend editor: no source datasource chosen, this datasource's own UID as
// the source (the frontend additionally rejects Timestral-type sources at edit time,
// which the backend cannot resolve), mixed, dashboard and expression sources, a
// missing Grafana service account token, and a missing service URL.
func (d *TimestralDatasource) guard(m model, ownUID string) error {
	switch {
	case m.SourceDatasourceUID == "":
		return errors.New("Choose a source datasource to forecast.")
	case m.SourceDatasourceUID == ownUID:
		return errors.New("Choose an original metrics datasource; Timestral cannot use itself or another Timestral datasource.")
	case m.SourceDatasourceUID == "-- Mixed --" || m.SourceDatasourceUID == "-- Dashboard --" || strings.HasPrefix(m.SourceDatasourceUID, "__expr__"):
		return errors.New("Choose a datasource that returns numeric time series. Mixed, dashboard and expression datasources are not supported.")
	case d.grafanaSAToken == "":
		return errors.New("Grafana service account token is not configured. Add it in the datasource settings.")
	case d.serviceURL == "":
		return errors.New("Enter the URL of your Timestral inference service. Open the Timestral datasource settings to configure it.")
	}
	return nil
}

// resolveGrafanaURL returns the Grafana base URL for /api/ds/query: the datasource
// setting first, then the app URL from the request context, then defaultGrafanaURL.
// AppURL often carries a trailing slash and can be unusable behind proxies, so the
// datasource setting is the reliable path; the doc tells admins to set it.
func (d *TimestralDatasource) resolveGrafanaURL(ctx context.Context) string {
	if d.grafanaURL != "" {
		return d.grafanaURL
	}
	if cfg := backend.GrafanaConfigFromContext(ctx); cfg != nil {
		if appURL, err := cfg.AppURL(); err == nil && appURL != "" {
			return strings.TrimSuffix(appURL, "/")
		}
	}
	return defaultGrafanaURL
}

// fetchSourceFrames runs the source query against Grafana's /api/ds/query endpoint
// with the service account token and returns the decoded frames. The source query
// model is forwarded untouched except for refId, datasource, intervalMs (step in
// milliseconds) and maxDataPoints (window slots plus one so both window ends stay in
// the grid); from/to are millisecond strings per that API. A non-2xx status or a
// result-level error fails the query with that message.
func (d *TimestralDatasource) fetchSourceFrames(ctx context.Context, m *model, start, end int64) ([]*data.Frame, error) {
	var source map[string]any
	if len(m.SourceQuery) > 0 {
		// json.Number keeps integers in the source model byte-exact, e.g. nanosecond thresholds.
		dec := json.NewDecoder(bytes.NewReader(m.SourceQuery))
		dec.UseNumber()
		if err := dec.Decode(&source); err != nil {
			return nil, errors.New("The source query model is not a JSON object.")
		}
	}
	if source == nil {
		source = map[string]any{}
	}
	source["refId"] = "source"
	source["datasource"] = map[string]any{"uid": m.SourceDatasourceUID}
	source["intervalMs"] = m.StepSeconds * 1000
	// +1 keeps both window ends in the grid, matching the frontend's request.
	source["maxDataPoints"] = (end-start)/m.StepSeconds + 1
	body, err := json.Marshal(map[string]any{
		"queries": []any{source},
		"from":    strconv.FormatInt(start*1000, 10),
		"to":      strconv.FormatInt(end*1000, 10),
	})
	if err != nil {
		return nil, err
	}
	grafanaURL := d.resolveGrafanaURL(ctx)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, grafanaURL+"/api/ds/query", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+d.grafanaSAToken)
	resp, err := d.httpClient.Do(r)
	if err != nil {
		return nil, fmt.Errorf("Grafana query failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var payload struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &payload)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("Grafana rejected the service account token (HTTP %d). Check the Grafana service account token in the datasource settings.", resp.StatusCode)
		}
		if payload.Message != "" {
			return nil, fmt.Errorf("Source query failed with HTTP %d: %s", resp.StatusCode, payload.Message)
		}
		return nil, fmt.Errorf("Source query failed with HTTP %d.", resp.StatusCode)
	}
	var envelope struct {
		Results map[string]struct {
			Status int               `json:"status"`
			Error  string            `json:"error"`
			Frames []json.RawMessage `json:"frames"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("decode Grafana query response: %w", err)
	}
	result, ok := envelope.Results["source"]
	if !ok {
		return nil, errors.New("Source query failed: Grafana returned no result for the source query.")
	}
	if result.Error != "" {
		return nil, errors.New(result.Error)
	}
	if result.Status != http.StatusOK {
		return nil, fmt.Errorf("Source query failed with status %d.", result.Status)
	}
	frames := make([]*data.Frame, 0, len(result.Frames))
	for _, rawFrame := range result.Frames {
		var f data.Frame
		if err := jsoniter.Unmarshal(rawFrame, &f); err != nil {
			return nil, fmt.Errorf("decode source frame: %w", err)
		}
		frames = append(frames, &f)
	}
	return frames, nil
}

// inputSeries is one series of the POST /forecast request body.
type inputSeries struct {
	// ID identifies the series, "series-N" in extraction order, and is echoed by the
	// response.
	ID string `json:"id"`
	// Timestamps is the complete step grid in Unix seconds, strictly increasing.
	Timestamps []int64 `json:"timestamps"`
	// Values holds one observation per timestamp; nil marks a missing slot.
	Values []*float64 `json:"values"`
	// Min is the physical lower bound the service clips forecasts to; omitted when nil.
	Min *float64 `json:"min,omitempty"`
	// Max is the physical upper bound the service clips forecasts to; omitted when nil.
	Max *float64 `json:"max,omitempty"`
}

// forecastRequest is the POST /forecast body.
type forecastRequest struct {
	// Series is the extracted series, at most maxSeries entries.
	Series []inputSeries `json:"series"`
	// StepSeconds is the step_seconds grid the timestamps must lie on.
	StepSeconds int64 `json:"step_seconds"`
	// PredictionLength is the number of future steps to forecast (prediction_length).
	PredictionLength int64 `json:"prediction_length"`
	// Backtest requests holdout validation (backtest).
	Backtest bool `json:"backtest"`
	// BacktestLength is the trailing holdout length in steps (backtest_length).
	BacktestLength int64 `json:"backtest_length"`
}

// forecastSeries is one series of the /forecast response.
type forecastSeries struct {
	// ID echoes the request series it answers.
	ID string `json:"id"`
	// Observed is the normalized history (observed).
	Observed struct {
		// Timestamps is the normalized grid in Unix seconds.
		Timestamps []int64 `json:"timestamps"`
		// Values holds one value per timestamp; nil marks a gap.
		Values []*float64 `json:"values"`
	} `json:"observed"`
	// Forecast is the future quantiles (forecast).
	Forecast struct {
		// Timestamps is the future grid in Unix seconds.
		Timestamps []int64 `json:"timestamps"`
		// P10 is the nominal 10th percentile per future step (p10).
		P10 []float64 `json:"p10"`
		// P50 is the median per future step (p50).
		P50 []float64 `json:"p50"`
		// P90 is the nominal 90th percentile per future step (p90).
		P90 []float64 `json:"p90"`
	} `json:"forecast"`
	// Backtest holds the holdout validation; nil when the request did not ask for one.
	Backtest *forecastBacktest `json:"backtest"`
	// Diagnostics carries per-series context, coverage and clipping info; it is
	// surfaced in frame metadata.
	Diagnostics map[string]any `json:"diagnostics"`
}

// forecastBacktest is the holdout validation of one series in the /forecast response.
type forecastBacktest struct {
	// Timestamps is the holdout grid in Unix seconds.
	Timestamps []int64 `json:"timestamps"`
	// Actual is the observed holdout value per step; nil marks a gap (actual).
	Actual []*float64 `json:"actual"`
	// P10 is the holdout's 10th percentile predicted from the training prefix (p10).
	P10 []float64 `json:"p10"`
	// P50 is the holdout's median predicted from the training prefix (p50).
	P50 []float64 `json:"p50"`
	// P90 is the holdout's 90th percentile predicted from the training prefix (p90).
	P90 []float64 `json:"p90"`
	// MAE is the holdout median absolute error; nil when no actuals are finite (mae).
	MAE *float64 `json:"mae"`
	// NaiveMAE is the persistence baseline's median absolute error; nil when no
	// actuals are finite (naive_mae).
	NaiveMAE *float64 `json:"naive_mae"`
	// IntervalCoverage is the fraction of finite actuals inside the p10-p90 band; nil
	// when no actuals are finite (interval_coverage).
	IntervalCoverage *float64 `json:"interval_coverage"`
}

// forecastResponse is the decoded /forecast response.
type forecastResponse struct {
	// Model is the served model identifier, surfaced in frame metadata (model).
	Model string `json:"model"`
	// Revision is the pinned model revision (revision).
	Revision string `json:"revision"`
	// GeneratedAt is the service's generation time in Unix seconds (generated_at).
	GeneratedAt float64 `json:"generated_at"`
	// CacheHit reports whether the service served this response from cache (cache_hit).
	CacheHit bool `json:"cache_hit"`
	// InferenceSeconds is the service's inference wall time (inference_seconds).
	InferenceSeconds float64 `json:"inference_seconds"`
	// Series is the per-series results, in request order (series).
	Series []forecastSeries `json:"series"`
}

// forecast calls the Timestral service's POST /forecast endpoint with the extracted
// series. The Bearer token is sent only when configured; the service deployment
// accepts tokenless requests. The request context governs cancellation; there are no
// retries. A non-200 status becomes a query error via serviceError, so the 503 a
// warming service returns is visible to alerting rather than reading as NoData.
func (d *TimestralDatasource) forecast(ctx context.Context, m *model, series []inputSeries) (*forecastResponse, error) {
	body, err := json.Marshal(forecastRequest{
		Series:           series,
		StepSeconds:      m.StepSeconds,
		PredictionLength: m.PredictionLength,
		Backtest:         m.Backtest,
		BacktestLength:   m.BacktestLength,
	})
	if err != nil {
		return nil, err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, d.serviceURL+"/forecast", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/json")
	// The service token is optional: a deployment without one accepts tokenless requests.
	if d.apiToken != "" {
		r.Header.Set("Authorization", "Bearer "+d.apiToken)
	}
	resp, err := d.httpClient.Do(r)
	if err != nil {
		return nil, fmt.Errorf("Timestral service request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, serviceError(resp.StatusCode, resp.Header.Get("Retry-After"), raw)
	}
	var forecast forecastResponse
	if err := json.Unmarshal(raw, &forecast); err != nil {
		return nil, fmt.Errorf("Invalid response from the Timestral service: %w", err)
	}
	return &forecast, nil
}

// serviceError builds the query error for a non-200 /forecast response: the FastAPI
// detail message when the body carries one, an access-denied message for 401/403
// where the service and source access cannot be distinguished, and the Retry-After
// header appended on 503.
func serviceError(status int, retryAfter string, body []byte) error {
	message := fmt.Sprintf("The Timestral service returned HTTP %d.", status)
	var payload struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal(body, &payload) == nil && payload.Detail != "" {
		message = payload.Detail
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		message = "Access was denied. Check the service API token and your access to the selected source datasource."
	case status == http.StatusServiceUnavailable && retryAfter != "":
		message = fmt.Sprintf("%s (Retry-After: %s)", message, retryAfter)
	}
	return fmt.Errorf("Timestral: %s", message)
}

// bucket is one step slot while gridding source points: the latest finite sample wins
// and originalMs breaks ties between samples mapping to the same slot.
type bucket struct {
	// value is the winning sample; nil when only missing samples landed in the slot.
	value *float64
	// originalMs is the winning sample's original timestamp in milliseconds.
	originalMs int64
}

// extracted is the output of extractSeries, with the lookup maps keyed by series ID.
type extracted struct {
	// series is the gridded input for the /forecast request, in extraction order.
	series []inputSeries
	// units maps a series ID to its unit, from the query override or the source
	// field's config.
	units map[string]string
	// names maps a series ID to its display name, used for frame names and field
	// prefixes.
	names map[string]string
	// sourceLabels maps a series ID to the source field's labels, replayed on output
	// fields so Grafana alerting can key instances by them.
	sourceLabels map[string]data.Labels
}

// extractSeries ports plugin/src/frames.ts extractSeries. It converts long frames to
// wide, buckets source points onto the step grid keeping the latest finite sample per
// bucket, validates each gridded series, and builds display names from sorted label
// pairs with numeric suffixes for duplicates. Frames without a time field (before or
// after conversion) are skipped, matching the frontend. It fails when no numeric time
// series is found or when more than maxSeries series come back, so the error is
// visible to alerting instead of an empty response.
func extractSeries(frames []*data.Frame, m *model, step, start, end int64) (*extracted, error) {
	out := &extracted{
		units:        map[string]string{},
		names:        map[string]string{},
		sourceLabels: map[string]data.Labels{},
	}
	used := map[string]bool{}
	for _, frame := range frames {
		if frame == nil {
			continue
		}
		if frame.TimeSeriesSchema().Type == data.TimeSeriesTypeLong {
			wide, err := data.LongToWide(frame, nil)
			if err != nil {
				continue
			}
			frame = wide
		}
		var timeField *data.Field
		var numeric []*data.Field
		for _, field := range frame.Fields {
			switch {
			case field.Type().Time() && timeField == nil:
				timeField = field
			case field.Type().Numeric():
				numeric = append(numeric, field)
			}
		}
		if timeField == nil {
			continue
		}
		for _, field := range numeric {
			name := displayName(frame, field, len(numeric), m, used)
			buckets := map[int64]*bucket{}
			for i := 0; i < timeField.Len(); i++ {
				ms, ok := timeMillis(timeField, i)
				if !ok {
					continue
				}
				originalSec := ms / 1000
				ts := originalSec / step * step
				if originalSec < start || originalSec > end || ts < start || ts > end {
					continue
				}
				value, _ := field.FloatAt(i)
				if math.IsNaN(value) {
					if _, seen := buckets[ts]; !seen {
						buckets[ts] = &bucket{originalMs: ms}
					}
					continue
				}
				if math.Abs(value) > 1e30 {
					return nil, errors.New("Source values must have an absolute value no greater than 1e30.")
				}
				if previous, seen := buckets[ts]; !seen || previous.value == nil || ms >= previous.originalMs {
					v := value
					buckets[ts] = &bucket{value: &v, originalMs: ms}
				}
			}
			if len(buckets) == 0 {
				continue
			}
			timestamps := make([]int64, (end-start)/step+1)
			for i := range timestamps {
				timestamps[i] = start + int64(i)*step
			}
			observations := make([]*float64, len(timestamps))
			for i, ts := range timestamps {
				if b, ok := buckets[ts]; ok {
					observations[i] = b.value
				}
			}
			if err := checkSeries(name, observations, m); err != nil {
				return nil, err
			}
			id := fmt.Sprintf("series-%d", len(out.series)+1)
			out.series = append(out.series, inputSeries{
				ID:         id,
				Timestamps: timestamps,
				Values:     observations,
				Min:        m.Min,
				Max:        m.Max,
			})
			unit := m.Unit
			if unit == "" && field.Config != nil {
				unit = field.Config.Unit
			}
			out.units[id] = unit
			out.names[id] = name
			out.sourceLabels[id] = field.Labels
		}
	}
	switch {
	case len(out.series) == 0:
		return nil, errors.New("The source query returned no numeric time series. Use a range query with a time field and numeric value fields; logs, traces, instant queries and string-only tables cannot be forecast.")
	case len(out.series) > maxSeries:
		return nil, fmt.Errorf("The source query returned %d series; the Timestral service accepts at most %d.", len(out.series), maxSeries)
	}
	return out, nil
}

// checkSeries enforces the service's data requirements on one gridded series: at
// least minimumContext slots, minimumFinite finite observations, 50% coverage, and a
// sample in the last three slots. When backtesting, the training prefix before the
// holdout must meet the same thresholds via checkTraining.
func checkSeries(name string, observations []*float64, m *model) error {
	finite := 0
	for _, value := range observations {
		if value != nil {
			finite++
		}
	}
	if len(observations) < minimumContext || finite < minimumFinite || float64(finite)/float64(len(observations)) < 0.5 {
		return fmt.Errorf("%s: need at least 64 sample slots, 48 finite observations and 50%% coverage. Choose a longer-lived series or adjust the history and sample interval.", name)
	}
	for _, value := range observations[len(observations)-3:] {
		if value != nil {
			if !m.Backtest {
				return nil
			}
			cut := len(observations) - int(m.BacktestLength)
			if cut < 0 {
				cut = 0
			}
			return checkTraining(name, observations[:cut])
		}
	}
	return fmt.Errorf("%s: the last three samples are missing. Check that the source is still reporting, or use a historical range end.", name)
}

// checkTraining enforces the slot, finite-observation and coverage thresholds on the
// training prefix before the holdout.
func checkTraining(name string, training []*float64) error {
	finite := 0
	for _, value := range training {
		if value != nil {
			finite++
		}
	}
	if len(training) < minimumContext || finite < minimumFinite || float64(finite)/float64(len(training)) < 0.5 {
		return fmt.Errorf("%s: the training history before the holdout needs 64 sample slots, 48 finite observations and 50%% coverage. Add history or shorten the holdout.", name)
	}
	return nil
}

// displayName builds a series display name: the query's seriesLabel, else the field's
// DisplayNameFromDS, else the frame name joined to the field name when the frame has
// multiple numeric fields, else whichever of frame or field name is set. Sorted
// label pairs are appended in braces, and duplicates gain [2], [3]... suffixes; used
// tracks names already taken within one query.
func displayName(frame *data.Frame, field *data.Field, numeric int, m *model, used map[string]bool) string {
	labelPairs := ""
	if len(field.Labels) > 0 {
		keys := make([]string, 0, len(field.Labels))
		for key := range field.Labels {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		pairs := make([]string, 0, len(keys))
		for _, key := range keys {
			pairs = append(pairs, key+"="+field.Labels[key])
		}
		labelPairs = strings.Join(pairs, ", ")
	}
	base := m.SeriesLabel
	if base == "" && field.Config != nil {
		base = field.Config.DisplayNameFromDS
	}
	if base == "" {
		if numeric > 1 {
			base = frame.Name
			if base != "" {
				base += nameSeparator
			}
			base += field.Name
		} else {
			base = frame.Name
			if base == "" {
				base = field.Name
			}
		}
	}
	candidate := base
	if labelPairs != "" {
		candidate += " {" + labelPairs + "}"
	}
	name := candidate
	for suffix := 2; used[name]; suffix++ {
		name = fmt.Sprintf("%s [%d]", candidate, suffix)
	}
	used[name] = true
	return name
}

// timeMillis returns a time field entry's timestamp in milliseconds; ok is false for
// null timestamps.
func timeMillis(field *data.Field, i int) (int64, bool) {
	switch value := field.At(i).(type) {
	case time.Time:
		return value.UnixMilli(), true
	case *time.Time:
		if value == nil {
			return 0, false
		}
		return value.UnixMilli(), true
	default:
		return 0, false
	}
}

// numberField ports the frontend numberField visual config so panels render
// identically: lineWidth 2 for value fields, dashed lineWidth 1 for quantile bands
// with the p90 field filling to its p10 counterpart at 24% opacity, a fixed color
// when given, and the series unit.
func numberField(name string, values any, unit, color string, labels data.Labels) *data.Field {
	custom := map[string]any{"lineWidth": 2}
	lower := strings.HasSuffix(name, "p10")
	upper := strings.HasSuffix(name, "p90")
	if lower || upper {
		custom = map[string]any{
			"lineWidth":   1,
			"lineStyle":   map[string]any{"fill": "dash", "dash": []int{4, 4}},
			"fillOpacity": 0,
			"hideFrom":    map[string]any{"legend": false},
		}
		if upper {
			custom["fillOpacity"] = 24
			custom["fillBelowTo"] = strings.TrimSuffix(name, "p90") + "p10"
		}
	}
	field := data.NewField(name, labels, values)
	config := &data.FieldConfig{Unit: unit, Custom: custom}
	if color != "" {
		config.Color = map[string]any{"mode": "fixed", "fixedColor": color}
	}
	field.Config = config
	return field
}

// frameMeta builds the output frame metadata: the preferred visualization plus the
// custom model, revision, generatedAt, cacheHit, inferenceSeconds and per-series
// diagnostics keys the frontend displays.
func frameMeta(f *forecastResponse, series *forecastSeries, visualization data.VisType) *data.FrameMeta {
	return &data.FrameMeta{
		PreferredVisualization: visualization,
		Custom: map[string]any{
			"model":            f.Model,
			"revision":         f.Revision,
			"generatedAt":      f.GeneratedAt,
			"cacheHit":         f.CacheHit,
			"inferenceSeconds": f.InferenceSeconds,
			"diagnostics":      series.Diagnostics,
		},
	}
}

// newFrame assembles an output frame with its name, refId and metadata.
func newFrame(name, refID string, meta *data.FrameMeta, fields ...*data.Field) *data.Frame {
	frame := data.NewFrame(name, fields...)
	frame.RefID = refID
	frame.Meta = meta
	return frame
}

// times converts Unix seconds into the time.Time values of a Time field.
func times(secs []int64) []time.Time {
	out := make([]time.Time, len(secs))
	for i, sec := range secs {
		out[i] = time.Unix(sec, 0).UTC()
	}
	return out
}

// single wraps one nullable value for the single-row summary fields.
func single(value *float64) []*float64 {
	return []*float64{value}
}

// resultFrames ports plugin/src/frames.ts resultFrames. It renders each response
// series in the query's mode: "summary" as a nine-column single-row table, "backtest"
// as actuals against the holdout quantiles (series without a backtest are skipped),
// "forecast" as either a single quantile field or the two-frame pair of filtered
// actuals plus the p10/p50/p90 forecast. Field names carry the series label prefix
// when the response has more than one series. Output numeric fields carry the source
// series labels so Grafana alerting can key instances by them.
func resultFrames(f *forecastResponse, m *model, ex *extracted, visibleFromMs int64) data.Frames {
	var frames data.Frames
	for i := range f.Series {
		series := &f.Series[i]
		unit := m.Unit
		if unit == "" {
			unit = ex.units[series.ID]
		}
		label := ex.names[series.ID]
		if label == "" {
			label = series.ID
		}
		labels := ex.sourceLabels[series.ID]
		if labels == nil {
			labels = data.Labels{}
		}
		prefix := ""
		if len(f.Series) > 1 {
			prefix = label + nameSeparator
		}
		switch m.Mode {
		case "summary":
			meta := frameMeta(f, series, data.VisTypeTable)
			var latest *float64
			for _, value := range series.Observed.Values {
				if value != nil {
					latest = value
				}
			}
			median := series.Forecast.P50
			var endValue, peak, peakP90 *float64
			if len(median) > 0 {
				v := median[len(median)-1]
				endValue = &v
				p := slices.Max(median)
				peak = &p
				p90 := slices.Max(series.Forecast.P90)
				peakP90 = &p90
			}
			var change, changePercent *float64
			if endValue != nil && latest != nil {
				c := *endValue - *latest
				change = &c
				if *latest != 0 {
					cp := 100 * c / math.Abs(*latest)
					changePercent = &cp
				}
			}
			var backtestMAE, naiveMAE, coverage *float64
			if series.Backtest != nil {
				backtestMAE = series.Backtest.MAE
				naiveMAE = series.Backtest.NaiveMAE
				coverage = series.Backtest.IntervalCoverage
			}
			frames = append(frames, newFrame(label, m.RefID, meta,
				numberField(prefix+"Latest actual", single(latest), unit, "", labels),
				numberField(prefix+"Forecast end p50", single(endValue), unit, "", labels),
				numberField(prefix+"Forecast peak p50", single(peak), unit, "", labels),
				numberField(prefix+"Forecast peak p90", single(peakP90), unit, "", labels),
				numberField(prefix+"Predicted change", single(change), unit, "", labels),
				numberField(prefix+"Predicted change %", single(changePercent), "percent", "", labels),
				numberField(prefix+"Backtest MAE", single(backtestMAE), unit, "", labels),
				numberField(prefix+"Naive MAE", single(naiveMAE), unit, "", labels),
				numberField(prefix+"Backtest interval coverage", single(coverage), "percentunit", "", labels),
			))
		case "backtest":
			backtest := series.Backtest
			if backtest == nil {
				continue
			}
			meta := frameMeta(f, series, data.VisTypeGraph)
			frames = append(frames, newFrame(label, m.RefID, meta,
				data.NewField("Time", nil, times(backtest.Timestamps)),
				numberField(prefix+"Actual", backtest.Actual, unit, "#73BF69", labels),
				numberField(prefix+"Backtest p10", backtest.P10, unit, "#5794F2", labels),
				numberField(prefix+"Backtest p50", backtest.P50, unit, "#FF9830", labels),
				numberField(prefix+"Backtest p90", backtest.P90, unit, "#5794F2", labels),
			))
		default:
			meta := frameMeta(f, series, data.VisTypeGraph)
			if quantile := m.Quantile; quantile == "p10" || quantile == "p50" || quantile == "p90" {
				values := series.Forecast.P50
				color := "#FF9830"
				switch quantile {
				case "p10":
					values = series.Forecast.P10
					color = "#5794F2"
				case "p90":
					values = series.Forecast.P90
					color = "#5794F2"
				}
				frames = append(frames, newFrame(label, m.RefID, meta,
					data.NewField("Time", nil, times(series.Forecast.Timestamps)),
					numberField(prefix+"Forecast "+quantile, values, unit, color, labels),
				))
				continue
			}
			var visibleTimes []time.Time
			var visibleValues []*float64
			for i, ts := range series.Observed.Timestamps {
				if ts*1000 >= visibleFromMs {
					visibleTimes = append(visibleTimes, time.Unix(ts, 0).UTC())
					visibleValues = append(visibleValues, series.Observed.Values[i])
				}
			}
			frames = append(frames, newFrame(label, m.RefID, meta,
				data.NewField("Time", nil, visibleTimes),
				numberField(prefix+"Actual", visibleValues, unit, "#73BF69", labels),
			))
			frames = append(frames, newFrame(label, m.RefID, meta,
				data.NewField("Time", nil, times(series.Forecast.Timestamps)),
				numberField(prefix+"Forecast p10", series.Forecast.P10, unit, "#5794F2", labels),
				numberField(prefix+"Forecast p50", series.Forecast.P50, unit, "#FF9830", labels),
				numberField(prefix+"Forecast p90", series.Forecast.P90, unit, "#5794F2", labels),
			))
		}
	}
	return frames
}

// CheckHealth validates the two dependencies queries rely on: the Timestral service's
// readiness endpoint (without auth) and, with the service account token, Grafana's
// own /api/org endpoint. Each failure mode gets its own message — missing settings,
// unreachable service, warming model, rejected token, unreachable Grafana — and
// both checks passing returns Ok.
func (d *TimestralDatasource) CheckHealth(ctx context.Context, _ *backend.CheckHealthRequest) (*backend.CheckHealthResult, error) {
	if d.serviceURL == "" {
		return healthError("Enter the URL of your Timestral inference service. Open the Timestral datasource settings to configure it."), nil
	}
	status, err := d.get(ctx, d.serviceURL+"/health/ready", "")
	if err != nil {
		return healthError(fmt.Sprintf("Cannot connect to the Timestral service at %s: %v. Check that the service is running and the service URL is correct.", d.serviceURL, err)), nil
	}
	if status != http.StatusOK {
		if status == http.StatusServiceUnavailable {
			return healthError("The service is reachable, but the model is not ready. Allow the first download to finish, then try again."), nil
		}
		return healthError(fmt.Sprintf("The Timestral service returned HTTP %d.", status)), nil
	}
	if d.grafanaSAToken == "" {
		return healthError("Grafana service account token is not configured. Add it in the datasource settings."), nil
	}
	grafanaURL := d.resolveGrafanaURL(ctx)
	status, err = d.get(ctx, grafanaURL+"/api/org", "Bearer "+d.grafanaSAToken)
	if err != nil {
		return healthError(fmt.Sprintf("Cannot reach Grafana at %s: %v. Set the Grafana URL in the datasource settings if Grafana is behind a proxy.", grafanaURL, err)), nil
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return healthError(fmt.Sprintf("Grafana rejected the service account token (HTTP %d). Check the token's role and expiry, then update it in the datasource settings.", status)), nil
	}
	if status != http.StatusOK {
		return healthError(fmt.Sprintf("Grafana returned HTTP %d when checking the service account token.", status)), nil
	}
	return &backend.CheckHealthResult{
		Status:  backend.HealthStatusOk,
		Message: "Timestral service is ready and the Grafana service account token is valid.",
	}, nil
}

// get issues a GET with the request context and an optional Authorization header and
// returns the HTTP status; the body is discarded.
func (d *TimestralDatasource) get(ctx context.Context, url, authorization string) (int, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	if authorization != "" {
		r.Header.Set("Authorization", authorization)
	}
	resp, err := d.httpClient.Do(r)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// healthError builds an error CheckHealth result with the given message.
func healthError(message string) *backend.CheckHealthResult {
	return &backend.CheckHealthResult{Status: backend.HealthStatusError, Message: message}
}
