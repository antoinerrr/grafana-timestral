// Package main serves the Timestral datasource backend over the Grafana plugin protocol.
package main

import (
	"log"

	"github.com/grafana/grafana-plugin-sdk-go/backend/datasource"
)

// pluginID must match the "id" field in plugin.json.
const pluginID = "antoinerrr-timestral-datasource"

// main starts the plugin server with automatic instance management: Grafana builds one
// datasource per configured instance through NewTimestralDatasource and routes
// QueryData and CheckHealth requests to it.
func main() {
	if err := datasource.Manage(pluginID, NewTimestralDatasource, datasource.ManageOpts{}); err != nil {
		log.Fatalln(err)
	}
}
