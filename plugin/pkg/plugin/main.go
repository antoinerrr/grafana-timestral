package main

import (
	"log"

	"github.com/grafana/grafana-plugin-sdk-go/backend/datasource"
)

const pluginID = "antoinerrr-timestral-datasource"

func main() {
	if err := datasource.Manage(pluginID, NewTimestralDatasource, datasource.ManageOpts{}); err != nil {
		log.Fatalln(err)
	}
}
