package main

import (
	"fmt"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/newrelic/nri-rabbitmq/src/args"
	"github.com/newrelic/nri-rabbitmq/src/client"
	"github.com/newrelic/nri-rabbitmq/src/data"
	"github.com/newrelic/nri-rabbitmq/src/data/consts"
	"github.com/newrelic/nri-rabbitmq/src/inventory"
	"github.com/newrelic/nri-rabbitmq/src/metrics"

	"github.com/newrelic/infra-integrations-sdk/v3/data/event"
	"github.com/newrelic/infra-integrations-sdk/v3/integration"
	"github.com/newrelic/infra-integrations-sdk/v3/log"
	"github.com/newrelic/infra-integrations-sdk/v3/persist"
)

const (
	integrationName = "com.newrelic.rabbitmq"
	success         = "ok"
	NotRunning      = "not running"
	RunningUnknown  = "unknown"
)

var (
	integrationVersion = "0.0.0"
	gitCommit          = ""
	buildDate          = ""
)

func main() {
	var argList args.ArgumentList
	// Create Integration
	rabbitmqIntegration, err := integration.New(integrationName, integrationVersion, integration.Args(&argList))
	exitOnError(err)

	exitOnError(args.SetGlobalArgs(argList))

	if argList.ShowVersion {
		fmt.Printf(
			"New Relic %s integration Version: %s, Platform: %s, GoVersion: %s, GitCommit: %s, BuildDate: %s\n",
			strings.Title(strings.Replace(integrationName, "com.newrelic.", "", 1)),
			integrationVersion,
			fmt.Sprintf("%s/%s", runtime.GOOS, runtime.GOARCH),
			runtime.Version(),
			gitCommit,
			buildDate)
		os.Exit(0)
	}

	log.SetupLogging(args.GlobalArgs.Verbose)

	rabbitData := getNeededData()
	clusterName := rabbitData.overview.ClusterName

	var pairsGate *metrics.BindingPairsGate // set when this run sends the binding pair events

	if args.GlobalArgs.HasMetrics() {
		metrics.CollectVhostMetrics(rabbitmqIntegration, rabbitData.vhosts, rabbitData.connections, clusterName)

		metricEntities := getMetricEntities(rabbitData)
		metrics.CollectEntityMetrics(rabbitmqIntegration, rabbitData.bindings, clusterName, metricEntities...)

		if !args.GlobalArgs.DisableBindingPairs && !queuesOverLimit(rabbitData.queues) {
			if gate := newBindingPairsGate(clusterName, rabbitData.bindings); gate.Due(time.Now()) {
				metrics.CollectBindingPairs(rabbitmqIntegration, rabbitData.bindings, clusterName)
				pairsGate = gate
			}
		}
	}

	if args.GlobalArgs.HasInventory() {
		inventory.CollectInventory(rabbitmqIntegration, rabbitData.nodes, clusterName)
	}

	if args.GlobalArgs.HasEvents() {
		alivenessTest(rabbitmqIntegration, rabbitData.aliveness, clusterName)
		healthcheckTest(rabbitmqIntegration, rabbitData.nodes, clusterName)
	}

	if len(rabbitmqIntegration.Entities) > 0 {
		err = rabbitmqIntegration.Publish()
		if err != nil {
			log.Error("Error publishing integration: %v", err)
			exitOnError(err)
		}
	}

	if pairsGate != nil {
		pairsGate.Sent() // only after a successful publish, so a failed one is retried on the next run
	}
}

type allData struct {
	overview    *data.OverviewData
	vhosts      []*data.VhostData
	nodes       []*data.NodeData
	queues      []*data.QueueData
	exchanges   []*data.ExchangeData
	connections []*data.ConnectionData
	bindings    []*data.BindingData
	healthcheck []*data.NodeTest
	aliveness   []*data.VhostTest
}

func getNeededData() *allData {
	rabbitData := new(allData)
	exitIfError(client.CollectEndpoint(client.NodesEndpoint, &rabbitData.nodes), "Error collecting Node data: %v")
	exitIfError(client.CollectEndpoint(client.OverviewEndpoint, &rabbitData.overview), "Error collecting Overview data: %v")
	if args.GlobalArgs.HasMetrics() {
		exitIfError(client.CollectEndpoint(client.ConnectionsEndpoint, &rabbitData.connections), "Error collecting Connections data: %v")
		exitIfError(client.CollectEndpoint(client.BindingsEndpoint, &rabbitData.bindings), "Error collecting Bindings data: %v")
		exitIfError(client.CollectEndpoint(client.VhostsEndpoint, &rabbitData.vhosts), "Error collecting Vhost data: %v")
		exitIfError(client.CollectEndpoint(client.QueuesEndpoint, &rabbitData.queues), "Error collecting Queue data: %v")
		exitIfError(client.CollectEndpoint(client.ExchangesEndpoint, &rabbitData.exchanges), "Error collecting Exchange data: %v")
	} else if args.GlobalArgs.HasEvents() {
		exitIfError(client.CollectEndpoint(client.VhostsEndpoint, &rabbitData.vhosts), "Error collecting Vhost data: %v")
	}
	if args.GlobalArgs.HasEvents() {
		getEventData(rabbitData)
	}
	return rabbitData
}

func getEventData(rabbitData *allData) {
	if len(rabbitData.vhosts) > 0 {
		rabbitData.aliveness = make([]*data.VhostTest, len(rabbitData.vhosts))
		for i, vhost := range rabbitData.vhosts {
			vhostTest := &data.VhostTest{
				Vhost: vhost,
				Test:  new(data.TestData),
			}
			endpoint := fmt.Sprintf(client.AlivenessTestEndpoint, url.PathEscape(vhost.Name))
			if err := client.CollectEndpoint(endpoint, vhostTest.Test); err != nil {
				vhostTest.Test.Status = "error"
				vhostTest.Test.Reason = err.Error()
			}
			rabbitData.aliveness[i] = vhostTest
		}
	}
}

func getMetricEntities(apiData *allData) []data.EntityData {
	i := 0
	// Make the length the size of nodes and exchanges but capacity the length + size of queues. This is to accommodate the chance that there are more
	// queues than can be collected.
	dataItems := make([]data.EntityData, len(apiData.nodes)+len(apiData.exchanges), len(apiData.nodes)+len(apiData.exchanges)+len(apiData.queues))

	for _, v := range apiData.nodes {
		dataItems[i] = v
		i++
	}
	for _, v := range apiData.exchanges {
		dataItems[i] = v
		i++
	}

	queueLength := getFilteredQueueCount(apiData.queues)
	if queueLength > args.GlobalArgs.QueuesMaxLimit && args.GlobalArgs.QueuesMaxLimit != 0 {
		log.Error("There are %d queues in collection, the maximum amount of queues to collect is %d. Use the queue whitelist or regex configuration parameter to limit collection size.", queueLength, args.GlobalArgs.QueuesMaxLimit)
		return dataItems
	}

	// keeping this message here so all queue limit stuff are together.
	if args.GlobalArgs.QueuesMaxLimit == 0 && !args.GlobalArgs.DisableEntities {
		log.Warn("QueuesMaxLimit has been disabled (=0) but the entities generation has not been disabled (DisableEntities) this could cause huge time and memory increase when metrics are processed by the Agent")
	}

	for _, v := range apiData.queues {
		dataItems = append(dataItems, v)
	}
	return dataItems
}

// newBindingPairsGate opens the small state file with the last send; without it the gate is stateless.
func newBindingPairsGate(clusterName string, bindings []*data.BindingData) *metrics.BindingPairsGate {
	store, err := persist.NewFileStore(persist.DefaultPath("com.newrelic.rabbitmq.binding-pairs"), log.NewStdErr(args.GlobalArgs.Verbose), 48*time.Hour)
	if err != nil {
		log.Debug("Cannot open the binding pairs state file: %v", err)
		store = nil
	}
	key := fmt.Sprintf("%s:%d:%s", args.GlobalArgs.Hostname, args.GlobalArgs.Port, clusterName)
	return metrics.NewBindingPairsGate(store, key, clusterName, args.GlobalArgs.BindingPairsInterval, bindings)
}

// queuesOverLimit reports whether QueuesMaxLimit drops every queue entity; binding-pair events must not recreate them.
func queuesOverLimit(queues []*data.QueueData) bool {
	return args.GlobalArgs.QueuesMaxLimit != 0 && getFilteredQueueCount(queues) > args.GlobalArgs.QueuesMaxLimit
}

func getFilteredQueueCount(queuesData []*data.QueueData) int {
	queueCount := 0
	for _, queueData := range queuesData {
		if args.GlobalArgs.IncludeEntity(queueData.Name, "queue", queueData.Vhost) {
			queueCount++
		}
	}

	return queueCount
}

func exitIfError(err error, format string, args ...interface{}) {
	if err != nil {
		log.Error(format, append(args, err))
		os.Exit(1)
	}
}

func exitOnError(err error) {
	if err != nil {
		os.Exit(-1)
	}
}

func alivenessTest(rabbitmqIntegration *integration.Integration, vhostTests []*data.VhostTest, clusterName string) {
	if rabbitmqIntegration != nil {
		for _, vhostTest := range vhostTests {
			if vhostTest.Test.Status != success {
				e, _, err := data.CreateEntity(rabbitmqIntegration, vhostTest.Vhost.Name, consts.VhostType, vhostTest.Vhost.Name, clusterName)
				if err != nil {
					log.Error("Error creating vhost entity [%s]: %v", vhostTest.Vhost.Name, err)
					continue
				}

				// Don't add events for the entity if we are skipping its collection
				if e != nil {
					description := fmt.Sprintf("Response [%s] for vhost [%s]: %s", vhostTest.Test.Status, vhostTest.Vhost.Name, vhostTest.Test.Reason)
					exitIfError(e.AddEvent(event.New(description, "integration")), "Error adding event: %v")
				}
			}
		}
	}
}

func healthcheckTest(rabbitmqIntegration *integration.Integration, nodes []*data.NodeData, clusterName string) {
	if rabbitmqIntegration != nil {
		for _, node := range nodes {
			if node.Running != nil && *node.Running {
				continue
			}

			running := NotRunning
			if node.Running == nil {
				running = RunningUnknown
			}

			e, _, err := node.GetEntity(rabbitmqIntegration, clusterName)
			if err != nil {
				log.Error("Error creating node entity [%s]: %v", node.Name, err)
				return
			}

			// Don't add events for the entity if we are skipping its collection
			if e != nil {
				description := fmt.Sprintf("Response is [%s] for node [%s] running status", running, node.Name)
				exitIfError(e.AddEvent(event.New(description, "integration")), "Error adding event: %v")
			}
		}
	}
}
