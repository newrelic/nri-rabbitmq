package metrics

import (
	"fmt"
	"strings"

	"github.com/newrelic/nri-rabbitmq/src/args"
	"github.com/newrelic/nri-rabbitmq/src/data"
	"github.com/newrelic/nri-rabbitmq/src/data/consts"

	"github.com/newrelic/infra-integrations-sdk/v3/data/metric"
	"github.com/newrelic/infra-integrations-sdk/v3/integration"
	"github.com/newrelic/infra-integrations-sdk/v3/log"
)

var vhostMetrics = []struct {
	metricName string
	state      string
	sourceType metric.SourceType
}{
	{"vhost.connectionsTotal", "total", metric.GAUGE},
	{"vhost.connectionsStarting", "starting", metric.GAUGE},
	{"vhost.connectionsTuning", "tuning", metric.GAUGE},
	{"vhost.connectionsOpening", "opening", metric.GAUGE},
	{"vhost.connectionsRunning", "running", metric.GAUGE},
	{"vhost.connectionsFlow", "flow", metric.GAUGE},
	{"vhost.connectionsBlocking", "blocking", metric.GAUGE},
	{"vhost.connectionsBlocked", "blocked", metric.GAUGE},
	{"vhost.connectionsClosing", "closing", metric.GAUGE},
	{"vhost.connectionsClosed", "closed", metric.GAUGE},
}

// CollectEntityMetrics ...
func CollectEntityMetrics(rabbitmqIntegration *integration.Integration, bindings []*data.BindingData, clusterName string, dataItems ...data.EntityData) {
	bindingStats := collectBindingStats(bindings)
	for _, dataItem := range dataItems {
		entity, metricNamespace, err := dataItem.GetEntity(rabbitmqIntegration, clusterName)
		if err != nil {
			log.Error("Could not create %s entity [%s]: %v", dataItem.EntityType(), dataItem.EntityName(), err)
			continue
		}
		if entity == nil {
			log.Debug("Not creating %s entity [%s] due to config", dataItem.EntityType(), dataItem.EntityName())
			continue
		}

		metricSet := entity.NewMetricSet(getSampleName(dataItem.EntityType()), metricNamespace...)
		warnIfError(metricSet.MarshalMetrics(dataItem), "Error collecting metrics for [%s:%s]", dataItem.EntityType(), dataItem.EntityName())

		if queue, ok := dataItem.(*data.QueueData); ok {
			populateBindingMetric(queue.Name, queue.Vhost, consts.QueueType, metricSet, bindingStats)
			// separate attributes so the entity definition can tag the queue for relationship lookups
			setMetric(metricSet, "vhost", queue.Vhost, metric.ATTRIBUTE)
			setMetric(metricSet, "queue_name", queue.Name, metric.ATTRIBUTE)
			if !args.GlobalArgs.DisableEntities {
				queue.CollectInventory(entity, bindingStats)
			}
		}

		if exchange, ok := dataItem.(*data.ExchangeData); ok {
			populateBindingMetric(exchange.Name, exchange.Vhost, consts.ExchangeType, metricSet, bindingStats)
			setMetric(metricSet, "vhost", exchange.Vhost, metric.ATTRIBUTE)
			if exchange.Name != "" { // the default exchange has no name to tag
				setMetric(metricSet, "exchange_name", exchange.Name, metric.ATTRIBUTE)
			}
			if !args.GlobalArgs.DisableEntities {
				exchange.CollectInventory(entity, bindingStats)
			}
		}
	}
}

// CollectVhostMetrics collects the metrics for VHost entities
func CollectVhostMetrics(rabbitmqIntegration *integration.Integration, vhosts []*data.VhostData, connections []*data.ConnectionData, clusterName string) {
	connStats := collectConnectionStats(connections)
	for _, vhost := range vhosts {
		if entity, metricNamespace, err := data.CreateEntity(rabbitmqIntegration, vhost.Name, consts.VhostType, vhost.Name, clusterName); err != nil {
			log.Error("Could not create vhost entity [%s]: %v", vhost.Name, err)
		} else if entity != nil {
			metricSet := entity.NewMetricSet(getSampleName(consts.VhostType), metricNamespace...)
			for _, connStatus := range vhostMetrics {
				connKey := connKey{vhost.Name, connStatus.state}
				setMetric(metricSet, connStatus.metricName, connStats[connKey], connStatus.sourceType)
			}
		}
	}
}

func getSampleName(entityType string) string {
	namespace := entityType
	return fmt.Sprintf("Rabbitmq%sSample", strings.Title(namespace))
}

func warnIfError(err error, format string, args ...interface{}) {
	if err != nil {
		log.Warn(format, append(args, err))
	}
}

func setMetric(metricSet *metric.Set, metricName string, metricValue interface{}, metricType metric.SourceType) {
	if err := metricSet.SetMetric(metricName, metricValue, metricType); err != nil {
		log.Error("There was an error when trying to set metric value: %s", err)
	}
}

func populateBindingMetric(entityName, vhost, entityType string, metricSet *metric.Set, bindingsStats data.BindingStats) {
	count := 0
	if bindingsStats != nil {
		key := data.BindingKey{Vhost: vhost, EntityName: entityName, EntityType: entityType}
		if stat := bindingsStats[key]; stat != nil {
			count = len(stat.Destination) + len(stat.Source)
		}
	}
	setMetric(metricSet, entityType+".bindings", count, metric.GAUGE)
}
