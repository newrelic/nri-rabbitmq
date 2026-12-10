package metrics

import (
	"fmt"
	"hash/fnv"
	"sort"
	"strings"
	"time"

	"github.com/newrelic/nri-rabbitmq/src/args"
	"github.com/newrelic/nri-rabbitmq/src/data"
	"github.com/newrelic/nri-rabbitmq/src/data/consts"

	"github.com/newrelic/infra-integrations-sdk/v3/data/metric"
	"github.com/newrelic/infra-integrations-sdk/v3/integration"
	"github.com/newrelic/infra-integrations-sdk/v3/log"
	"github.com/newrelic/infra-integrations-sdk/v3/persist"
)

const (
	bindingPairSample = "RabbitmqBindingPairSample"

	// bindingPairsWindow is the fallback gate's window; it must cover a run (~4 runs at 15s).
	bindingPairsWindow = time.Minute
	// bindingPairsMinGap is the earliest an early send (after the bindings changed) can follow the last send.
	// It bounds churny clusters (per-consumer queues) to 2 sends per hour.
	bindingPairsMinGap = 30 * time.Minute
)

type pairKey struct{ vhost, source, destination, destinationType string }

// bindingPairs returns each distinct exchange -> destination pair with its number of bindings (routing keys).
// Default-exchange bindings (implicit, one per queue; the producer's routing key covers them) and broker-named
// "amq." queues (never linked, and the ones that churn most) are skipped, and so is an exchange bound to itself.
// Pairs with a filtered-out exchange or destination are skipped too: no entity would exist to link, and they must not move the hash.
func bindingPairs(bindings []*data.BindingData) map[pairKey]int {
	pairs := map[pairKey]int{}
	for _, b := range bindings {
		if b.Source == "" || (b.DestinationType == "queue" && strings.HasPrefix(b.Destination, "amq.")) ||
			(b.DestinationType == "exchange" && b.Destination == b.Source) ||
			!args.GlobalArgs.IncludeEntity(b.Source, consts.ExchangeType, b.Vhost) ||
			!args.GlobalArgs.IncludeEntity(b.Destination, b.DestinationType, b.Vhost) {
			continue
		}
		pairs[pairKey{b.Vhost, b.Source, b.Destination, b.DestinationType}]++
	}
	return pairs
}

// pairsHash identifies the set of pairs and their counts, to tell whether the bindings changed since the last send.
func pairsHash(pairs map[pairKey]int) string {
	lines := make([]string, 0, len(pairs))
	for p, n := range pairs {
		lines = append(lines, fmt.Sprintf("%s|%s|%s|%s|%d", p.vhost, p.source, p.destination, p.destinationType, n))
	}
	sort.Strings(lines)
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.Join(lines, "\n")))
	return fmt.Sprintf("%x", h.Sum64())
}

type bindingPairsState struct{ Hash string }

// BindingPairsGate decides whether this run sends the pair events, and records the send.
// The integration is a one-shot process, so the last send lives in a small file store.
type BindingPairsGate struct {
	store       persist.Storer
	key         string
	clusterName string
	period      time.Duration
	hash        string
	stateful    bool
}

// NewBindingPairsGate builds the gate for this run's bindings. A nil store makes it stateless.
func NewBindingPairsGate(store persist.Storer, key, clusterName string, period time.Duration, bindings []*data.BindingData) *BindingPairsGate {
	return &BindingPairsGate{store: store, key: key, clusterName: clusterName, period: period, hash: pairsHash(bindingPairs(bindings))}
}

// Due says whether to send now: on the first run, once per period, and early when the bindings changed
// (at most every bindingPairsMinGap). If the state file cannot be written it falls back to a stateless gate
// (epoch time modulo the period, shifted by a per-cluster offset), so a read-only filesystem never sends every run.
// The relationship rules expire after 24h: the period must stay below that, and the default (8h) leaves room for late sends.
func (g *BindingPairsGate) Due(now time.Time) bool {
	if g.store != nil {
		var st bindingPairsState
		ts, err := g.store.Get(g.key, &st)
		switch {
		case err == nil:
			age := now.Sub(time.Unix(ts, 0))
			if age < g.period && !(st.Hash != g.hash && age >= bindingPairsMinGap) {
				return false
			}
		case err != persist.ErrNotFound:
			return epochGate(now, g.clusterName, g.period)
		}
		// Due. Check the state can be saved first, or a failed save would send on every run.
		if g.store.Save() == nil {
			g.stateful = true
			return true
		}
		log.Debug("Cannot save the binding pairs state, using the stateless gate")
	}
	return epochGate(now, g.clusterName, g.period)
}

// Sent records the send. Call it only after the events were published, so a failed publish is retried next run.
func (g *BindingPairsGate) Sent() {
	if !g.stateful {
		return
	}
	g.store.Set(g.key, bindingPairsState{Hash: g.hash})
	if err := g.store.Save(); err != nil {
		log.Warn("Cannot save the binding pairs state: %v", err)
	}
}

func epochGate(now time.Time, clusterName string, period time.Duration) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(clusterName))
	p := int64(period / time.Second)
	return (now.Unix()-int64(h.Sum32())%p)%p < int64(bindingPairsWindow/time.Second)
}

// CollectBindingPairs emits one RabbitmqBindingPairSample per distinct exchange -> destination pair,
// under the destination entity, from the bindings already fetched for this run.
func CollectBindingPairs(rabbitmqIntegration *integration.Integration, bindings []*data.BindingData, clusterName string) {
	for p, n := range bindingPairs(bindings) {
		entity, ns, err := data.CreateEntity(rabbitmqIntegration, p.destination, p.destinationType, p.vhost, clusterName)
		if err != nil {
			log.Error("Could not create %s entity [%s] for binding pair: %v", p.destinationType, p.destination, err)
			continue
		}
		if entity == nil {
			continue
		}
		ms := entity.NewMetricSet(bindingPairSample, ns...)
		setMetric(ms, "exchange_name", p.source, metric.ATTRIBUTE)
		setMetric(ms, "vhost", p.vhost, metric.ATTRIBUTE)
		setMetric(ms, "destination_type", p.destinationType, metric.ATTRIBUTE)
		setMetric(ms, "bindings", n, metric.GAUGE)
	}
}
