package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/grafana/grafana-plugin-sdk-go/backend"
	"github.com/grafana/grafana-plugin-sdk-go/data"
)

const (
	testStep  = int64(60)
	testStart = int64(1599989220)
	testEnd   = int64(1600000020)
	testSlots = int(180)
)

func wave(i int) float64 {
	return 50 + 10*math.Sin(float64(i)*2*math.Pi/288)
}

func p50At(i int) float64 {
	return 55 + 5*math.Sin(float64(i)*2*math.Pi/72)
}

func fullDatasource(serviceURL, grafanaURL string) *TimestralDatasource {
	return &TimestralDatasource{
		serviceURL:     serviceURL,
		grafanaURL:     grafanaURL,
		apiToken:       "svc-token",
		grafanaSAToken: "sa-token",
		httpClient:     &http.Client{},
	}
}

func queryRequest(modelJSON string) *backend.QueryDataRequest {
	return &backend.QueryDataRequest{
		PluginContext: backend.PluginContext{
			DataSourceInstanceSettings: &backend.DataSourceInstanceSettings{UID: "ts-uid"},
		},
		Queries: []backend.DataQuery{{
			RefID:     "A",
			JSON:      []byte(modelJSON),
			TimeRange: backend.TimeRange{From: time.Unix(testStart+6000, 0), To: time.Unix(testEnd, 0)},
		}},
	}
}

func baseModel() string {
	return `{"sourceDatasourceUid":"src-uid","sourceQuery":{"expr":"up","threshold":1712345678901234567},"historyHours":3,"stepSeconds":60,"predictionLength":72,"backtest":true,"backtestLength":72,"mode":"forecast","quantile":"all"}`
}

func runQuery(t *testing.T, ds *TimestralDatasource, modelJSON string) backend.DataResponse {
	t.Helper()
	res, err := ds.QueryData(context.Background(), queryRequest(modelJSON))
	if err != nil {
		t.Fatalf("QueryData returned error: %v", err)
	}
	return res.Responses["A"]
}

func cpuField(name string) *data.Field {
	values := make([]*float64, testSlots+1)
	for i := range values {
		v := wave(i)
		values[i] = &v
	}
	field := data.NewField(name, data.Labels{"__name__": "cpu", "host": "a"}, values)
	field.Config = &data.FieldConfig{Unit: "short"}
	return field
}

func sourceFrame(fields ...*data.Field) *data.Frame {
	times := make([]time.Time, testSlots+1)
	for i := range times {
		times[i] = time.Unix(testStart+int64(i)*testStep, 0).UTC()
	}
	return data.NewFrame("cpu", append([]*data.Field{data.NewField("Time", nil, times)}, fields...)...)
}

type capturedRequest struct {
	Authorization string
	Body          []byte
}

func serveGrafana(t *testing.T, frames ...*data.Frame) (*httptest.Server, *capturedRequest) {
	t.Helper()
	captured := &capturedRequest{}
	encoded := make([]json.RawMessage, 0, len(frames))
	for _, f := range frames {
		b, err := data.FrameToJSON(f, data.IncludeAll)
		if err != nil {
			t.Fatalf("encode frame: %v", err)
		}
		encoded = append(encoded, b)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.Authorization = r.Header.Get("Authorization")
		captured.Body = body
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": map[string]any{"source": map[string]any{"status": 200, "frames": encoded}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, captured
}

func serveForecast(t *testing.T, response *forecastResponse) (*httptest.Server, *capturedRequest) {
	t.Helper()
	captured := &capturedRequest{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.Authorization = r.Header.Get("Authorization")
		captured.Body = body
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(srv.Close)
	return srv, captured
}

func forecastFixture(t *testing.T, withBacktest bool, nSeries int) *forecastResponse {
	t.Helper()
	response := &forecastResponse{
		Model:            "5M",
		Revision:         "rev-1",
		GeneratedAt:      1600000050.5,
		CacheHit:         true,
		InferenceSeconds: 1.25,
		Series:           make([]forecastSeries, nSeries),
	}
	for s := range response.Series {
		series := &response.Series[s]
		series.ID = "series-" + string(rune('1'+s))
		series.Diagnostics = map[string]any{"context_points": testSlots + 1, "finite_points": testSlots + 1}
		for i := 0; i <= testSlots; i++ {
			series.Observed.Timestamps = append(series.Observed.Timestamps, testStart+int64(i)*testStep)
			v := wave(i)
			series.Observed.Values = append(series.Observed.Values, &v)
		}
		for i := 1; i <= 72; i++ {
			series.Forecast.Timestamps = append(series.Forecast.Timestamps, testEnd+int64(i)*testStep)
			p50 := p50At(i)
			series.Forecast.P10 = append(series.Forecast.P10, p50-3)
			series.Forecast.P50 = append(series.Forecast.P50, p50)
			series.Forecast.P90 = append(series.Forecast.P90, p50+3)
		}
		if withBacktest {
			backtest := &forecastBacktest{
				MAE:              floatPtr(2.5),
				NaiveMAE:         floatPtr(3.25),
				IntervalCoverage: floatPtr(0.8125),
			}
			for i := 0; i < 72; i++ {
				backtest.Timestamps = append(backtest.Timestamps, testEnd-int64(71-i)*testStep)
				v := wave(109 + i)
				backtest.Actual = append(backtest.Actual, &v)
				p50 := p50At(i + 1)
				backtest.P10 = append(backtest.P10, p50-3)
				backtest.P50 = append(backtest.P50, p50)
				backtest.P90 = append(backtest.P90, p50+3)
			}
			series.Backtest = backtest
		}
	}
	return response
}

func floatPtr(v float64) *float64 {
	return &v
}

func decodeJSONNumber(t *testing.T, raw []byte) any {
	t.Helper()
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return value
}

func assertJSONEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	expected := decodeJSONNumber(t, []byte(want))
	if !reflect.DeepEqual(decodeJSONNumber(t, got), expected) {
		t.Errorf("JSON mismatch:\ngot:  %s\nwant: %s", got, want)
	}
}

func requireNoError(t *testing.T, response backend.DataResponse) {
	t.Helper()
	if response.Error != nil {
		t.Fatalf("unexpected query error: %v", response.Error)
	}
}

func fieldCustom(t *testing.T, field *data.Field) map[string]any {
	t.Helper()
	if field.Config == nil || field.Config.Custom == nil {
		t.Fatalf("field %s has no custom config", field.Name)
	}
	return field.Config.Custom
}

func fixedColor(t *testing.T, field *data.Field) string {
	t.Helper()
	color, ok := field.Config.Color["fixedColor"].(string)
	if !ok {
		t.Fatalf("field %s has no fixed color: %#v", field.Name, field.Config.Color)
	}
	return color
}

func TestResolveWindow(t *testing.T) {
	cases := []struct {
		name         string
		nowMs, toMs  int64
		step         int64
		historyHours float64
		wantStart    int64
		wantEnd      int64
	}{
		{"now below range end", 1600000050000, 1700000000000, 60, 1, 1599996420, 1600000020},
		{"range end below now", 1700000000000, 1600000020000, 60, 1, 1599996420, 1600000020},
		{"unaligned end floors to step", 1700000000000, 1600000017000, 60, 1, 1599996360, 1599999960},
		{"step 300 alignment", 1700000000000, 1600000000000, 300, 168, 1599395100, 1599999900},
		{"fractional history hours", 1700000000000, 1600000020000, 60, 0.5, 1599998220, 1600000020},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			start, end := resolveWindow(c.nowMs, c.toMs, c.step, c.historyHours)
			if start != c.wantStart || end != c.wantEnd {
				t.Errorf("resolveWindow(%d, %d, %d, %v) = (%d, %d), want (%d, %d)",
					c.nowMs, c.toMs, c.step, c.historyHours, start, end, c.wantStart, c.wantEnd)
			}
		})
	}
}

func TestMergeModel(t *testing.T) {
	m, err := mergeModel(backend.DataQuery{RefID: "A", JSON: []byte(`{}`)})
	if err != nil {
		t.Fatalf("merge error: %v", err)
	}
	want := model{
		RefID:               "A",
		HistoryHours:        168,
		StepSeconds:         300,
		PredictionLength:    72,
		Backtest:            true,
		BacktestLength:      72,
		Mode:                "forecast",
		Quantile:            "all",
		SourceDatasourceUID: "",
	}
	if !reflect.DeepEqual(m, want) {
		t.Errorf("defaults merge = %#v, want %#v", m, want)
	}

	m, err = mergeModel(backend.DataQuery{RefID: "B", JSON: []byte(
		`{"sourceDatasourceUid":"src-uid","sourceQuery":{"expr":"up"},"historyHours":2.5,"stepSeconds":120,"predictionLength":10,"backtest":false,"backtestLength":20,"mode":"summary","min":0,"max":100,"unit":"percent","seriesLabel":"cpu","quantile":"p50"}`)})
	if err != nil {
		t.Fatalf("merge error: %v", err)
	}
	if m.HistoryHours != 2.5 || m.StepSeconds != 120 || m.PredictionLength != 10 || m.Backtest ||
		m.BacktestLength != 20 || m.Mode != "summary" || m.Unit != "percent" || m.SeriesLabel != "cpu" ||
		m.Quantile != "p50" || m.SourceDatasourceUID != "src-uid" {
		t.Errorf("overrides not applied: %#v", m)
	}
	if m.Min == nil || *m.Min != 0 || m.Max == nil || *m.Max != 100 {
		t.Errorf("min/max not applied: %#v", m)
	}
	if string(m.SourceQuery) != `{"expr":"up"}` {
		t.Errorf("source query not preserved: %s", m.SourceQuery)
	}
}

func TestQueryGuards(t *testing.T) {
	mixedMessage := "Choose a datasource that returns numeric time series. Mixed, dashboard and expression datasources are not supported."
	cases := []struct {
		name  string
		model string
		want  string
	}{
		{"missing source uid", `{"stepSeconds":60}`, "Choose a source datasource to forecast."},
		{"self datasource", `{"sourceDatasourceUid":"ts-uid","stepSeconds":60}`, "Choose an original metrics datasource; Timestral cannot use itself or another Timestral datasource."},
		{"mixed", `{"sourceDatasourceUid":"-- Mixed --","stepSeconds":60}`, mixedMessage},
		{"dashboard", `{"sourceDatasourceUid":"-- Dashboard --","stepSeconds":60}`, mixedMessage},
		{"expression", `{"sourceDatasourceUid":"__expr__abc","stepSeconds":60}`, mixedMessage},
		{"step below one", `{"sourceDatasourceUid":"src-uid","stepSeconds":0}`, "Sample interval must be an integer from 1 to 86,400 seconds."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ds := fullDatasource("http://127.0.0.1:1", "http://127.0.0.1:1")
			response := runQuery(t, ds, c.model)
			if response.Error == nil || response.Error.Error() != c.want {
				t.Errorf("error = %v, want %q", response.Error, c.want)
			}
		})
	}
	t.Run("missing grafana service account token", func(t *testing.T) {
		ds := fullDatasource("http://127.0.0.1:1", "http://127.0.0.1:1")
		ds.grafanaSAToken = ""
		response := runQuery(t, ds, `{"sourceDatasourceUid":"src-uid","stepSeconds":60}`)
		want := "Grafana service account token is not configured. Add it in the datasource settings."
		if response.Error == nil || response.Error.Error() != want {
			t.Errorf("error = %v, want %q", response.Error, want)
		}
	})
	t.Run("missing service url", func(t *testing.T) {
		ds := fullDatasource("", "http://127.0.0.1:1")
		response := runQuery(t, ds, `{"sourceDatasourceUid":"src-uid","stepSeconds":60}`)
		want := "Enter the URL of your Timestral inference service. Open the Timestral datasource settings to configure it."
		if response.Error == nil || response.Error.Error() != want {
			t.Errorf("error = %v, want %q", response.Error, want)
		}
	})
	t.Run("tokenless service", func(t *testing.T) {
		grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value")))
		service, captured := serveForecast(t, forecastFixture(t, true, 1))
		ds := fullDatasource(service.URL, grafana.URL)
		ds.apiToken = ""
		response := runQuery(t, ds, baseModel())
		requireNoError(t, response)
		if captured.Authorization != "" {
			t.Errorf("Authorization = %q, want none", captured.Authorization)
		}
	})
}

func TestGrafanaQueryBody(t *testing.T) {
	grafana, captured := serveGrafana(t, sourceFrame(cpuField("Value")))
	service, _ := serveForecast(t, forecastFixture(t, true, 1))
	ds := fullDatasource(service.URL, grafana.URL)
	response := runQuery(t, ds, baseModel())
	requireNoError(t, response)

	if captured.Authorization != "Bearer sa-token" {
		t.Errorf("Authorization = %q, want %q", captured.Authorization, "Bearer sa-token")
	}
	assertJSONEqual(t, captured.Body, `{
		"queries": [{
			"expr": "up",
			"threshold": 1712345678901234567,
			"refId": "source",
			"datasource": {"uid": "src-uid"},
			"intervalMs": 60000,
			"maxDataPoints": 181
		}],
		"from": "1599989220000",
		"to": "1600000020000"
	}`)
}

func TestForecastRequestBody(t *testing.T) {
	field := cpuField("Value")
	field.Set(10, nil)
	grafana, _ := serveGrafana(t, sourceFrame(field))
	service, captured := serveForecast(t, forecastFixture(t, true, 1))
	ds := fullDatasource(service.URL, grafana.URL)
	response := runQuery(t, ds, baseModel())
	requireNoError(t, response)

	if captured.Authorization != "Bearer svc-token" {
		t.Errorf("Authorization = %q, want %q", captured.Authorization, "Bearer svc-token")
	}
	var request forecastRequest
	if err := json.Unmarshal(captured.Body, &request); err != nil {
		t.Fatalf("decode forecast body: %v", err)
	}
	if request.StepSeconds != 60 || request.PredictionLength != 72 || !request.Backtest || request.BacktestLength != 72 {
		t.Errorf("forecast request scalars = %#v", request)
	}
	if len(request.Series) != 1 {
		t.Fatalf("series count = %d, want 1", len(request.Series))
	}
	series := request.Series[0]
	if series.ID != "series-1" {
		t.Errorf("series id = %q", series.ID)
	}
	if len(series.Timestamps) != 181 || series.Timestamps[0] != testStart || series.Timestamps[180] != testEnd {
		t.Errorf("timestamps wrong: len %d, first %d, last %d", len(series.Timestamps), series.Timestamps[0], series.Timestamps[180])
	}
	if len(series.Values) != 181 || series.Values[0] == nil || *series.Values[0] != wave(0) || series.Values[10] != nil {
		t.Errorf("values wrong: len %d, first %v, gap %v", len(series.Values), series.Values[0], series.Values[10])
	}
	if series.Min != nil || series.Max != nil {
		t.Errorf("min/max should be omitted: %#v", series)
	}
}

func TestQueryDataForecastAllQuantiles(t *testing.T) {
	grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value")))
	service, _ := serveForecast(t, forecastFixture(t, true, 1))
	ds := fullDatasource(service.URL, grafana.URL)
	response := runQuery(t, ds, baseModel())
	requireNoError(t, response)

	if len(response.Frames) != 2 {
		t.Fatalf("frame count = %d, want 2", len(response.Frames))
	}
	label := "cpu {__name__=cpu, host=a}"
	seriesLabels := data.Labels{"__name__": "cpu", "host": "a"}

	actualFrame := response.Frames[0]
	if actualFrame.Name != label || actualFrame.RefID != "A" {
		t.Errorf("actual frame name/refId = %q/%q", actualFrame.Name, actualFrame.RefID)
	}
	if actualFrame.Meta == nil || actualFrame.Meta.PreferredVisualization != data.VisTypeGraph {
		t.Errorf("actual frame meta = %#v", actualFrame.Meta)
	}
	custom := actualFrame.Meta.Custom.(map[string]any)
	if custom["model"] != "5M" || custom["revision"] != "rev-1" || custom["cacheHit"] != true ||
		custom["inferenceSeconds"] != 1.25 || custom["generatedAt"] != 1600000050.5 {
		t.Errorf("meta custom = %#v", custom)
	}
	if diagnostics, ok := custom["diagnostics"].(map[string]any); !ok || diagnostics["context_points"] != float64(testSlots+1) {
		t.Errorf("meta diagnostics = %#v", custom["diagnostics"])
	}
	if len(actualFrame.Fields) != 2 {
		t.Fatalf("actual frame fields = %d, want 2", len(actualFrame.Fields))
	}
	timeField := actualFrame.Fields[0]
	if timeField.Name != "Time" || timeField.Len() != 81 {
		t.Errorf("actual time field = %s len %d, want 81 visible points", timeField.Name, timeField.Len())
	}
	if got, want := timeField.At(0).(time.Time), time.Unix(testStart+6000, 0).UTC(); !got.Equal(want) {
		t.Errorf("visible filter start = %v, want %v", got, want)
	}
	actualField := actualFrame.Fields[1]
	if actualField.Name != "Actual" {
		t.Errorf("actual field name = %q", actualField.Name)
	}
	if !reflect.DeepEqual(actualField.Labels, seriesLabels) {
		t.Errorf("actual field labels = %#v", actualField.Labels)
	}
	if actualField.Config.Unit != "short" || fixedColor(t, actualField) != "#73BF69" {
		t.Errorf("actual field config = %#v", actualField.Config)
	}
	if lineWidth := fieldCustom(t, actualField)["lineWidth"]; lineWidth != 2 {
		t.Errorf("actual field lineWidth = %v", lineWidth)
	}
	if got, want := actualField.At(0).(*float64), wave(100); got == nil || *got != want {
		t.Errorf("actual value = %v, want %v", got, want)
	}

	forecastFrame := response.Frames[1]
	if forecastFrame.Name != label || len(forecastFrame.Fields) != 4 {
		t.Fatalf("forecast frame name/fields = %q/%d", forecastFrame.Name, len(forecastFrame.Fields))
	}
	if forecastFrame.Fields[0].Len() != 72 {
		t.Errorf("forecast time len = %d, want 72", forecastFrame.Fields[0].Len())
	}
	if got, want := forecastFrame.Fields[0].At(0).(time.Time), time.Unix(testEnd+testStep, 0).UTC(); !got.Equal(want) {
		t.Errorf("forecast start = %v, want %v", got, want)
	}
	colors := map[string]string{"Forecast p10": "#5794F2", "Forecast p50": "#FF9830", "Forecast p90": "#5794F2"}
	for _, field := range forecastFrame.Fields[1:] {
		if color, ok := colors[field.Name]; !ok || fixedColor(t, field) != color {
			t.Errorf("field %s color = %#v", field.Name, field.Config.Color)
		}
		if !reflect.DeepEqual(field.Labels, seriesLabels) {
			t.Errorf("field %s labels = %#v", field.Name, field.Labels)
		}
		delete(colors, field.Name)
	}
	if len(colors) != 0 {
		t.Errorf("missing forecast fields: %v", colors)
	}
	p10 := forecastFrame.Fields[1]
	p50 := forecastFrame.Fields[2]
	p90 := forecastFrame.Fields[3]
	for _, field := range []*data.Field{p10, p90} {
		config := fieldCustom(t, field)
		if config["lineWidth"] != 1 {
			t.Errorf("%s custom = %#v", field.Name, config)
		}
		lineStyle := config["lineStyle"].(map[string]any)
		if lineStyle["fill"] != "dash" || !reflect.DeepEqual(lineStyle["dash"], []int{4, 4}) {
			t.Errorf("%s lineStyle = %#v", field.Name, lineStyle)
		}
	}
	if fieldCustom(t, p10)["fillOpacity"] != 0 {
		t.Errorf("p10 fillOpacity = %v", fieldCustom(t, p10)["fillOpacity"])
	}
	p90Custom := fieldCustom(t, p90)
	if p90Custom["fillOpacity"] != 24 || p90Custom["fillBelowTo"] != "Forecast p10" {
		t.Errorf("p90 custom = %#v", p90Custom)
	}
	if fieldCustom(t, p50)["lineWidth"] != 2 {
		t.Errorf("p50 custom = %#v", fieldCustom(t, p50))
	}
	if got := p50.At(0).(float64); got != p50At(1) {
		t.Errorf("p50 first value = %v, want %v", got, p50At(1))
	}
}

func TestQueryDataForecastSingleQuantile(t *testing.T) {
	cases := []struct {
		quantile string
		color    string
	}{
		{"p10", "#5794F2"},
		{"p50", "#FF9830"},
		{"p90", "#5794F2"},
	}
	for _, c := range cases {
		t.Run(c.quantile, func(t *testing.T) {
			grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value")))
			service, _ := serveForecast(t, forecastFixture(t, true, 1))
			ds := fullDatasource(service.URL, grafana.URL)
			model := `{"sourceDatasourceUid":"src-uid","sourceQuery":{"expr":"up"},"historyHours":3,"stepSeconds":60,"predictionLength":72,"backtest":true,"backtestLength":72,"mode":"forecast","quantile":"` + c.quantile + `","unit":"percent"}`
			response := runQuery(t, ds, model)
			requireNoError(t, response)

			if len(response.Frames) != 1 {
				t.Fatalf("frame count = %d, want 1", len(response.Frames))
			}
			frame := response.Frames[0]
			if frame.Name != "cpu {__name__=cpu, host=a}" {
				t.Errorf("frame name = %q", frame.Name)
			}
			if len(frame.Fields) != 2 {
				t.Fatalf("fields = %d, want Time + one quantile", len(frame.Fields))
			}
			field := frame.Fields[1]
			if field.Name != "Forecast "+c.quantile {
				t.Errorf("field name = %q", field.Name)
			}
			if fixedColor(t, field) != c.color {
				t.Errorf("color = %#v", field.Config.Color)
			}
			if field.Config.Unit != "percent" {
				t.Errorf("unit = %q, want query override percent", field.Config.Unit)
			}
			if !reflect.DeepEqual(field.Labels, data.Labels{"__name__": "cpu", "host": "a"}) {
				t.Errorf("labels = %#v", field.Labels)
			}
			if field.Len() != 72 {
				t.Errorf("field len = %d, want 72 forecast points", field.Len())
			}
		})
	}
}

func TestQueryDataSummary(t *testing.T) {
	grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value")))
	service, _ := serveForecast(t, forecastFixture(t, true, 1))
	ds := fullDatasource(service.URL, grafana.URL)
	response := runQuery(t, ds, `{"sourceDatasourceUid":"src-uid","sourceQuery":{"expr":"up"},"historyHours":3,"stepSeconds":60,"predictionLength":72,"backtest":true,"backtestLength":72,"mode":"summary"}`)
	requireNoError(t, response)

	if len(response.Frames) != 1 {
		t.Fatalf("frame count = %d, want 1", len(response.Frames))
	}
	frame := response.Frames[0]
	if frame.Name != "cpu {__name__=cpu, host=a}" || frame.RefID != "A" {
		t.Errorf("frame name/refId = %q/%q", frame.Name, frame.RefID)
	}
	if frame.Meta == nil || frame.Meta.PreferredVisualization != data.VisTypeTable {
		t.Errorf("meta = %#v", frame.Meta)
	}
	wantNames := []string{
		"Latest actual", "Forecast end p50", "Forecast peak p50", "Forecast peak p90",
		"Predicted change", "Predicted change %", "Backtest MAE", "Naive MAE", "Backtest interval coverage",
	}
	if len(frame.Fields) != len(wantNames) {
		t.Fatalf("field count = %d, want %d", len(frame.Fields), len(wantNames))
	}
	for i, want := range wantNames {
		if frame.Fields[i].Name != want {
			t.Errorf("field %d name = %q, want %q", i, frame.Fields[i].Name, want)
		}
		if !reflect.DeepEqual(frame.Fields[i].Labels, data.Labels{"__name__": "cpu", "host": "a"}) {
			t.Errorf("field %q labels = %#v", want, frame.Fields[i].Labels)
		}
	}
	latest := wave(180)
	end := p50At(72)
	peak := 60.0
	wantValues := []*float64{
		&latest, &end, &peak, floatPtr(63),
		floatPtr(end - latest), floatPtr(100 * (end - latest) / math.Abs(latest)),
		floatPtr(2.5), floatPtr(3.25), floatPtr(0.8125),
	}
	for i, want := range wantValues {
		if got := frame.Fields[i].At(0).(*float64); got == nil || *got != *want {
			t.Errorf("field %q value = %v, want %v", wantNames[i], got, *want)
		}
	}
	units := map[string]string{
		"Latest actual": "short", "Predicted change %": "percent", "Backtest interval coverage": "percentunit",
	}
	for name, unit := range units {
		for _, field := range frame.Fields {
			if field.Name == name && field.Config.Unit != unit {
				t.Errorf("field %q unit = %q, want %q", name, field.Config.Unit, unit)
			}
		}
	}
}

func TestQueryDataBacktest(t *testing.T) {
	grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value")))
	service, _ := serveForecast(t, forecastFixture(t, true, 1))
	ds := fullDatasource(service.URL, grafana.URL)
	response := runQuery(t, ds, `{"sourceDatasourceUid":"src-uid","sourceQuery":{"expr":"up"},"historyHours":3,"stepSeconds":60,"predictionLength":72,"backtest":true,"backtestLength":72,"mode":"backtest"}`)
	requireNoError(t, response)

	if len(response.Frames) != 1 {
		t.Fatalf("frame count = %d, want 1", len(response.Frames))
	}
	frame := response.Frames[0]
	wantNames := []string{"Time", "Actual", "Backtest p10", "Backtest p50", "Backtest p90"}
	wantColors := map[string]string{"Actual": "#73BF69", "Backtest p10": "#5794F2", "Backtest p50": "#FF9830", "Backtest p90": "#5794F2"}
	if len(frame.Fields) != len(wantNames) {
		t.Fatalf("field count = %d, want %d", len(frame.Fields), len(wantNames))
	}
	for i, want := range wantNames {
		if frame.Fields[i].Name != want {
			t.Errorf("field %d name = %q, want %q", i, frame.Fields[i].Name, want)
		}
		if color, ok := wantColors[want]; ok && fixedColor(t, frame.Fields[i]) != color {
			t.Errorf("field %q color = %#v", want, frame.Fields[i].Config.Color)
		}
	}
	if got, want := frame.Fields[0].Len(), 72; got != want {
		t.Errorf("backtest time len = %d, want %d", got, want)
	}
	if got, want := frame.Fields[0].At(0).(time.Time), time.Unix(testEnd-71*testStep, 0).UTC(); !got.Equal(want) {
		t.Errorf("backtest start = %v, want %v", got, want)
	}

	t.Run("null backtest returns no frames", func(t *testing.T) {
		grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value")))
		service, _ := serveForecast(t, forecastFixture(t, false, 1))
		ds := fullDatasource(service.URL, grafana.URL)
		response := runQuery(t, ds, `{"sourceDatasourceUid":"src-uid","sourceQuery":{"expr":"up"},"historyHours":3,"stepSeconds":60,"predictionLength":72,"backtest":false,"backtestLength":72,"mode":"backtest"}`)
		requireNoError(t, response)
		if len(response.Frames) != 0 {
			t.Errorf("frame count = %d, want 0", len(response.Frames))
		}
	})
}

func TestQueryDataSeriesCap(t *testing.T) {
	fields := make([]*data.Field, 17)
	for i := range fields {
		fields[i] = cpuField("Value")
	}
	grafana, _ := serveGrafana(t, sourceFrame(fields...))
	ds := fullDatasource("http://127.0.0.1:1", grafana.URL)
	response := runQuery(t, ds, baseModel())
	if response.Error == nil || !strings.Contains(response.Error.Error(), "returned 17 series; the Timestral service accepts at most 16") {
		t.Errorf("error = %v, want 16-series cap message", response.Error)
	}
}

func TestQueryDataTwoSeriesNames(t *testing.T) {
	grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value"), cpuField("Value")))
	service, _ := serveForecast(t, forecastFixture(t, false, 2))
	ds := fullDatasource(service.URL, grafana.URL)
	response := runQuery(t, ds, baseModel())
	requireNoError(t, response)

	label1 := "cpu \u00B7 Value {__name__=cpu, host=a}"
	label2 := "cpu \u00B7 Value {__name__=cpu, host=a} [2]"
	wantNames := []string{label1, label1, label2, label2}
	if len(response.Frames) != len(wantNames) {
		t.Fatalf("frame count = %d, want %d", len(response.Frames), len(wantNames))
	}
	for i, want := range wantNames {
		if response.Frames[i].Name != want {
			t.Errorf("frame %d name = %q, want %q", i, response.Frames[i].Name, want)
		}
	}
	actual := response.Frames[0].Fields[1]
	if actual.Name != label1+" \u00B7 Actual" {
		t.Errorf("field name = %q", actual.Name)
	}
	forecastP50 := response.Frames[3].Fields[2]
	if forecastP50.Name != label2+" \u00B7 Forecast p50" {
		t.Errorf("field name = %q", forecastP50.Name)
	}
	if !reflect.DeepEqual(forecastP50.Labels, data.Labels{"__name__": "cpu", "host": "a"}) {
		t.Errorf("labels = %#v", forecastP50.Labels)
	}
}

func TestServiceErrorsSurfaceAsQueryErrors(t *testing.T) {
	t.Run("503 with retry after", func(t *testing.T) {
		grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value")))
		service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "15")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "Inference queue is full; retry later."})
		}))
		t.Cleanup(service.Close)
		ds := fullDatasource(service.URL, grafana.URL)
		response := runQuery(t, ds, baseModel())
		if response.Error == nil {
			t.Fatal("expected error, got none")
		}
		if !strings.Contains(response.Error.Error(), "Inference queue is full; retry later.") ||
			!strings.Contains(response.Error.Error(), "Retry-After: 15") {
			t.Errorf("error = %v", response.Error)
		}
		if len(response.Frames) != 0 {
			t.Errorf("frames = %d, want 0 on error", len(response.Frames))
		}
	})
	t.Run("401 access denied", func(t *testing.T) {
		grafana, _ := serveGrafana(t, sourceFrame(cpuField("Value")))
		service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "Authentication required."})
		}))
		t.Cleanup(service.Close)
		ds := fullDatasource(service.URL, grafana.URL)
		response := runQuery(t, ds, baseModel())
		want := "Timestral: Access was denied. Check the service API token and your access to the selected source datasource."
		if response.Error == nil || response.Error.Error() != want {
			t.Errorf("error = %v, want %q", response.Error, want)
		}
	})
	t.Run("source query result error", func(t *testing.T) {
		service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(service.Close)
		grafana := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"results":{"source":{"status":400,"error":"bad query: invalid promql"}}}`))
		}))
		t.Cleanup(grafana.Close)
		ds := fullDatasource(service.URL, grafana.URL)
		response := runQuery(t, ds, baseModel())
		want := "bad query: invalid promql"
		if response.Error == nil || response.Error.Error() != want {
			t.Errorf("error = %v, want %q", response.Error, want)
		}
	})
}

func TestCheckHealth(t *testing.T) {
	readyService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health/ready" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}))
	t.Cleanup(readyService.Close)
	warmingService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"detail":"Model is not ready."}`))
	}))
	t.Cleanup(warmingService.Close)
	orgOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/org" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	t.Cleanup(orgOK.Close)
	orgForbidden := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"Forbidden"}`))
	}))
	t.Cleanup(orgForbidden.Close)

	t.Run("both checks pass", func(t *testing.T) {
		ds := fullDatasource(readyService.URL, orgOK.URL)
		result, err := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{})
		if err != nil {
			t.Fatalf("CheckHealth error: %v", err)
		}
		if result.Status != backend.HealthStatusOk {
			t.Errorf("status = %v (%s)", result.Status, result.Message)
		}
	})
	t.Run("service unreachable", func(t *testing.T) {
		ds := fullDatasource("http://127.0.0.1:1", orgOK.URL)
		result, _ := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{})
		if result.Status != backend.HealthStatusError || !strings.Contains(result.Message, "Cannot connect to the Timestral service") {
			t.Errorf("result = %v (%s)", result.Status, result.Message)
		}
	})
	t.Run("service warming up", func(t *testing.T) {
		ds := fullDatasource(warmingService.URL, orgOK.URL)
		result, _ := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{})
		if result.Status != backend.HealthStatusError || !strings.Contains(result.Message, "model is not ready") {
			t.Errorf("result = %v (%s)", result.Status, result.Message)
		}
	})
	t.Run("missing service url", func(t *testing.T) {
		ds := fullDatasource("", orgOK.URL)
		result, _ := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{})
		if result.Status != backend.HealthStatusError || !strings.Contains(result.Message, "Enter the URL of your Timestral inference service") {
			t.Errorf("result = %v (%s)", result.Status, result.Message)
		}
	})
	t.Run("service account token rejected", func(t *testing.T) {
		ds := fullDatasource(readyService.URL, orgForbidden.URL)
		result, _ := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{})
		if result.Status != backend.HealthStatusError || !strings.Contains(result.Message, "rejected the service account token") {
			t.Errorf("result = %v (%s)", result.Status, result.Message)
		}
	})
	t.Run("grafana unreachable", func(t *testing.T) {
		ds := fullDatasource(readyService.URL, "http://127.0.0.1:1")
		result, _ := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{})
		if result.Status != backend.HealthStatusError || !strings.Contains(result.Message, "Cannot reach Grafana") {
			t.Errorf("result = %v (%s)", result.Status, result.Message)
		}
	})
	t.Run("missing service account token", func(t *testing.T) {
		ds := fullDatasource(readyService.URL, orgOK.URL)
		ds.grafanaSAToken = ""
		result, _ := ds.CheckHealth(context.Background(), &backend.CheckHealthRequest{})
		if result.Status != backend.HealthStatusError || !strings.Contains(result.Message, "Grafana service account token is not configured") {
			t.Errorf("result = %v (%s)", result.Status, result.Message)
		}
	})
}
