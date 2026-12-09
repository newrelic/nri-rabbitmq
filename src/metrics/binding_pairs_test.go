package metrics

import (
	"errors"
	"testing"
	"time"

	"github.com/newrelic/nri-rabbitmq/src/args"
	"github.com/newrelic/nri-rabbitmq/src/data"
	"github.com/newrelic/nri-rabbitmq/src/testutils"

	"github.com/newrelic/infra-integrations-sdk/v3/persist"
	"github.com/stretchr/testify/assert"
)

func TestCollectBindingPairs(t *testing.T) {
	i := testutils.GetTestingIntegration(t)
	CollectBindingPairs(i, []*data.BindingData{
		{Vhost: "/", Source: "ex1", Destination: "q1", DestinationType: "queue"},
		{Vhost: "/", Source: "ex1", Destination: "q1", DestinationType: "queue"}, // second routing key, same pair
		{Vhost: "/", Source: "ex1", Destination: "q2", DestinationType: "queue"},
		{Vhost: "/", Source: "", Destination: "q1", DestinationType: "queue"},             // default exchange: skipped
		{Vhost: "/", Source: "ex1", Destination: "amq.gen-abc", DestinationType: "queue"}, // broker-named queue: skipped
	}, "cluster")

	assert.Len(t, i.Entities, 2) // q1 and q2
	for _, e := range i.Entities {
		assert.Len(t, e.Metrics, 1)
		ms := e.Metrics[0]
		assert.Equal(t, "RabbitmqBindingPairSample", ms.Metrics["event_type"])
		assert.Equal(t, "ex1", ms.Metrics["exchange_name"])
		assert.Equal(t, "queue", ms.Metrics["destination_type"])
		if e.Metadata.Name == "//q1" || e.Metadata.Name == "/q1" {
			assert.EqualValues(t, 2, ms.Metrics["bindings"])
		}
	}
}

func TestCollectBindingPairs_ExchangeToExchange(t *testing.T) {
	i := testutils.GetTestingIntegration(t)
	CollectBindingPairs(i, []*data.BindingData{
		{Vhost: "/", Source: "ex-a", Destination: "ex-b", DestinationType: "exchange"},
	}, "cluster")

	assert.Len(t, i.Entities, 1)
	e := i.Entities[0]
	assert.Equal(t, "ra-exchange", e.Metadata.Namespace) // attached to the destination exchange
	assert.Equal(t, "ex-a", e.Metrics[0].Metrics["exchange_name"])
	assert.Equal(t, "exchange", e.Metrics[0].Metrics["destination_type"])
}

func TestCollectBindingPairs_SkipsExchangeBoundToItself(t *testing.T) {
	i := testutils.GetTestingIntegration(t)
	CollectBindingPairs(i, []*data.BindingData{
		{Vhost: "/", Source: "ex-a", Destination: "ex-a", DestinationType: "exchange"}, // self-loop: no information
		{Vhost: "/", Source: "ex-a", Destination: "ex-b", DestinationType: "exchange"},
		{Vhost: "/", Source: "ex-b", Destination: "ex-a", DestinationType: "exchange"}, // a cycle between two exchanges is kept
	}, "cluster")

	var sources []string // "<source>-><destination entity>" for every event emitted
	for _, e := range i.Entities {
		for _, ms := range e.Metrics {
			sources = append(sources, ms.Metrics["exchange_name"].(string)+"->"+e.Metadata.Name)
		}
	}
	assert.ElementsMatch(t, []string{"ex-a->foo:8000:/ex-b", "ex-b->foo:8000:/ex-a"}, sources)
}

// A pair whose exchange or destination is filtered out has no entity to link, so it is neither sent nor hashed.
func TestBindingPairs_SkipsFilteredEntities(t *testing.T) {
	defer func(saved args.RabbitMQArguments) { args.GlobalArgs = saved }(args.GlobalArgs)
	args.GlobalArgs.Exchanges = []string{"shown"}
	args.GlobalArgs.Queues = []string{"q1"}
	bindings := []*data.BindingData{
		{Vhost: "/", Source: "shown", Destination: "q1", DestinationType: "queue"},
		{Vhost: "/", Source: "hidden", Destination: "q1", DestinationType: "queue"}, // source exchange filtered
		{Vhost: "/", Source: "shown", Destination: "q2", DestinationType: "queue"},  // destination queue filtered
	}

	assert.Equal(t, map[pairKey]int{{"/", "shown", "q1", "queue"}: 1}, bindingPairs(bindings))

	i := testutils.GetTestingIntegration(t)
	CollectBindingPairs(i, bindings, "cluster")
	assert.Len(t, i.Entities, 1)
	assert.Equal(t, "shown", i.Entities[0].Metrics[0].Metrics["exchange_name"])
}

var (
	t0       = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	bindingA = []*data.BindingData{{Vhost: "/", Source: "ex", Destination: "q1", DestinationType: "queue"}}
	bindingB = append(append([]*data.BindingData{}, bindingA...), &data.BindingData{Vhost: "/", Source: "ex", Destination: "q2", DestinationType: "queue"})
)

// at moves the store's clock (it timestamps Set) and returns the same time for the gate.
func at(d time.Duration) time.Time {
	persist.SetNow(func() time.Time { return t0.Add(d) })
	return t0.Add(d)
}

func gate(store persist.Storer, b []*data.BindingData) *BindingPairsGate {
	return NewBindingPairsGate(store, "k", "cluster", 8*time.Hour, b)
}

func TestBindingPairsGate_FirstRunThenOncePerPeriod(t *testing.T) {
	defer persist.SetNow(time.Now)
	store := persist.NewInMemoryStore()

	g := gate(store, bindingA)
	assert.True(t, g.Due(at(0)), "first run sends whatever the time")
	g.Sent()
	assert.False(t, gate(store, bindingA).Due(at(15*time.Second)))
	assert.False(t, gate(store, bindingA).Due(at(7*time.Hour+59*time.Minute)))
	assert.True(t, gate(store, bindingA).Due(at(8*time.Hour)), "a period later")
}

func TestBindingPairsGate_LongestPeriod(t *testing.T) {
	defer persist.SetNow(time.Now)
	store := persist.NewInMemoryStore()
	g := NewBindingPairsGate(store, "k", "cluster", 23*time.Hour, bindingA)
	assert.True(t, g.Due(at(0)))
	g.Sent()

	assert.False(t, NewBindingPairsGate(store, "k", "cluster", 23*time.Hour, bindingA).Due(at(22*time.Hour+59*time.Minute)))
	assert.True(t, NewBindingPairsGate(store, "k", "cluster", 23*time.Hour, bindingA).Due(at(23*time.Hour)), "before the 24h expiry")
}

func TestBindingPairsGate_FailedPublishRetriesNextRun(t *testing.T) {
	defer persist.SetNow(time.Now)
	store := persist.NewInMemoryStore()

	assert.True(t, gate(store, bindingA).Due(at(0))) // Sent() never called: the publish failed
	assert.True(t, gate(store, bindingA).Due(at(15*time.Second)), "not recorded, so it is due again")
}

func TestBindingPairsGate_EarlySendWhenBindingsChange(t *testing.T) {
	defer persist.SetNow(time.Now)
	store := persist.NewInMemoryStore()
	g := gate(store, bindingA)
	assert.True(t, g.Due(at(0)))
	g.Sent()

	assert.False(t, gate(store, bindingB).Due(at(10*time.Minute)), "changed, but too soon after the last send")
	assert.True(t, gate(store, bindingB).Due(at(31*time.Minute)), "changed and past the minimum gap")
	assert.False(t, gate(store, bindingA).Due(at(31*time.Minute)), "unchanged bindings wait for the period")
}

type unwritableStore struct{ persist.Storer }

func (unwritableStore) Save() error { return errors.New("read-only file system") }

func TestBindingPairsGate_UnwritableStoreFallsBackToEpochGate(t *testing.T) {
	emits := 0
	for s := 0; s < int((8*time.Hour)/time.Second); s += 15 { // runs every 15s for one period
		store := unwritableStore{persist.NewInMemoryStore()} // each run is a new process: nothing was saved
		if gate(store, bindingA).Due(t0.Add(time.Duration(s) * time.Second)) {
			emits++
		}
	}
	assert.Equal(t, 4, emits, "an unwritable store must not make every run send")
}

func TestEpochGate(t *testing.T) {
	period := int(time.Hour / time.Second)

	seconds := 0
	for s := 0; s < 3*period; s++ { // three periods, one check per second
		if epochGate(t0.Add(time.Duration(s)*time.Second), "cluster", time.Hour) {
			seconds++
		}
	}
	assert.Equal(t, 3*int(bindingPairsWindow/time.Second), seconds) // one window per period
}
