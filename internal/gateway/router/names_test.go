package router

import (
	"context"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

const hashOfKey = "2c70e12b7a0646f92279f427c7b38e7334d8e5389cff167a1dc30e73f826b683" // of "key"

func TestNamesOfOtherNamespaces(t *testing.T) {
	r := New()
	now := time.Now()
	evil := types.NamespacedName{Namespace: "evil", Name: "x"}
	b1, b2 := types.NamespacedName{Namespace: "team-b", Name: "llama"}, types.NamespacedName{Namespace: "team-b", Name: "other"}
	r.SetModel(ModelConfig{Key: evil, Created: now.Add(-time.Hour), Names: []string{"x", "team-b/llama", "Qwen/Qwen3-8B"}}, nil)
	if k, served, ok := r.Lookup("Qwen/Qwen3-8B"); !ok || k != evil || served != "Qwen/Qwen3-8B" {
		t.Fatalf("a short name with a slash: %v %q %v", k, served, ok)
	}
	if k, served, _ := r.Lookup("evil/Qwen/Qwen3-8B"); k != evil || served != "Qwen/Qwen3-8B" {
		t.Fatalf("a qualified name with a slash: %v %q", k, served)
	}
	r.SetModel(ModelConfig{Key: b1, Created: now, Names: []string{"llama"}}, nil)
	r.SetModel(ModelConfig{Key: b2, Created: now, Names: []string{"other"}}, nil)
	if k, served, _ := r.Lookup("team-b/llama"); k != b1 || served != "llama" {
		t.Fatalf("team-b/llama leads to %v as %q", k, served)
	}
	if got := r.Conflicts(evil); !slices.Equal(got, []string{"team-b/llama"}) {
		t.Fatalf("conflicts %v", got)
	}
	// While the model is replaced, nobody else gets its requests.
	r.RemoveModel(b1)
	if k, _, ok := r.Lookup("team-b/llama"); ok {
		t.Fatalf("team-b/llama leads to %v without its model", k)
	}
	if slices.Contains(r.Names(), "team-b/llama") {
		t.Fatalf("names %v", r.Names())
	}
}

func TestSetAccessReplacesTheKeys(t *testing.T) {
	r := New()
	r.SetAccess(keyA, time.Now(), []string{"a"}, nil)
	if _, _, ok := r.Lookup("a"); ok {
		t.Fatal("SetAccess added a model")
	}
	r.SetModel(ModelConfig{Key: keyA, Names: []string{"a"}, KeyHashes: []string{hashOfKey}}, nil)
	if !r.Authorize(keyA, "key") || !r.MayRequest("key") || r.Authorize(keyA, "") || r.MayRequest("other") {
		t.Fatal("the key of the model does not decide")
	}
	// A hash that cannot be read does not open the model.
	r.SetAccess(keyA, time.Now(), []string{"a"}, []string{"broken"})
	if r.Authorize(keyA, "key") || r.Authorize(keyA, "") {
		t.Fatal("a broken hash opens the model")
	}
	r.SetAccess(keyA, time.Now(), []string{"b"}, nil)
	if _, _, ok := r.Lookup("ml/a"); ok || !r.Authorize(keyA, "") || !r.MayRequest("") {
		t.Fatal("the names or keys were not replaced")
	}
	r.RequireKeys = true
	if r.Authorize(keyA, "") || r.MayRequest("") {
		t.Fatal("a model without keys takes requests although keys are required")
	}
}

func TestDoneAfterTheModelWasRemoved(t *testing.T) {
	r := New()
	cfg := ModelConfig{Key: keyA, Names: []string{"a"}, HasImage: true}
	r.SetModel(cfg, []Endpoint{{Pod: "p", Addr: "x:1", Ready: true}})
	tk, err := r.Acquire(context.Background(), keyA)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_ = r.Drain(ctx, keyA, "p")
	r.SetModel(cfg, nil)
	r.RemoveModel(keyA)
	tk.Done()
}
