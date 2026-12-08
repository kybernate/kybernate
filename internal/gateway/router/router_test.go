package router

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

var keyA = types.NamespacedName{Namespace: "ml", Name: "a"}

func TestRouterQueuesUntilAReplicaIsReady(t *testing.T) {
	r := New()
	cfg := ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 2, MaxQueue: 1, QueueTimeout: 5 * time.Second, HasImage: true}
	r.SetModel(cfg, nil)
	demands := make(chan bool, 10)
	r.Demand = func(_ types.NamespacedName, first bool) { demands <- first }
	got := make(chan *Ticket, 1)
	go func() {
		tk, err := r.Acquire(context.Background(), keyA)
		if err != nil {
			t.Error(err)
		}
		got <- tk
	}()
	if first := <-demands; !first {
		t.Fatal("the demand should be for a first replica")
	}
	// The queue holds one request.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.Acquire(ctx, keyA); err != ErrQueueFull {
		t.Fatalf("second request: %v, want a full queue", err)
	}
	if need, first := r.NeedsReplica(keyA); !need || !first {
		t.Fatalf("needs replica %v first %v", need, first)
	}
	r.SetModel(cfg, []Endpoint{{Pod: "a-1", Addr: "10.0.0.1:8000", Ready: true}})
	select {
	case tk := <-got:
		if tk.Pod != "a-1" || !tk.Cold {
			t.Fatalf("ticket %+v", tk)
		}
		tk.Done()
	case <-time.After(2 * time.Second):
		t.Fatal("the request was not routed to the new replica")
	}
}

func TestRouterDrainWaitsForRequests(t *testing.T) {
	r := New()
	r.SetModel(ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 1, MaxReplicas: 1}, []Endpoint{{Pod: "a-1", Addr: "x:1", Ready: true}})
	tk, err := r.Acquire(context.Background(), keyA)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.Drain(context.Background(), keyA, "a-1") }()
	select {
	case err := <-done:
		t.Fatalf("drained with a request in flight: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	// No new request goes to a draining replica.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.Acquire(ctx, keyA); err == nil {
		t.Fatal("a request went to a draining replica")
	}
	tk.Done()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("drain did not end after the request")
	}
}

// A busy replica asks for another one while still serving.
func TestRouterAsksForMoreWhenBusy(t *testing.T) {
	r := New()
	r.SetModel(ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 1, MaxReplicas: 2}, []Endpoint{{Pod: "a-1", Addr: "x:1", Ready: true}})
	var more atomic.Int32
	r.Demand = func(_ types.NamespacedName, first bool) {
		if !first {
			more.Add(1)
		}
	}
	t1, _ := r.Acquire(context.Background(), keyA)
	t2, _ := r.Acquire(context.Background(), keyA)
	if more.Load() == 0 || t2.Pod != "a-1" {
		t.Fatalf("more %d, second ticket %+v", more.Load(), t2)
	}
	t1.Done()
	t2.Done()
}

// Two models with the same name in different namespaces: the older one
// keeps the name, the newer one reports the conflict and serves its other
// names. When the older one goes, the newer one takes the name.
func TestRouterNameConflicts(t *testing.T) {
	r := New()
	old := types.NamespacedName{Namespace: "team-a", Name: "llm"}
	young := types.NamespacedName{Namespace: "team-b", Name: "llm"}
	t0 := time.Now()
	r.SetModel(ModelConfig{Key: young, Created: t0, Names: []string{"llm", "llm-b"}}, nil)
	r.SetModel(ModelConfig{Key: old, Created: t0.Add(-time.Hour), Names: []string{"llm"}}, nil)
	if k, _ := r.Lookup("llm"); k != old {
		t.Fatalf("llm goes to %v, want the older model", k)
	}
	if k, _ := r.Lookup("llm-b"); k != young {
		t.Fatalf("llm-b goes to %v", k)
	}
	if c := r.Conflicts(young); len(c) != 1 || c[0] != "llm" {
		t.Fatalf("conflicts of the younger model: %v", c)
	}
	// A later update of the younger model does not take the name back.
	r.SetModel(ModelConfig{Key: young, Created: t0, Names: []string{"llm", "llm-b"}}, nil)
	if k, _ := r.Lookup("llm"); k != old {
		t.Fatalf("llm moved to %v", k)
	}
	r.RemoveModel(old)
	r.SetModel(ModelConfig{Key: young, Created: t0, Names: []string{"llm", "llm-b"}}, nil)
	if k, _ := r.Lookup("llm"); k != young || len(r.Conflicts(young)) != 0 {
		t.Fatalf("after the older model is gone: llm goes to %v, conflicts %v", k, r.Conflicts(young))
	}
}
