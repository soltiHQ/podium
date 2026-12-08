package wire_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/soltiHQ/control-plane/domain/model"
	"github.com/soltiHQ/control-plane/domain/wire"
)

const testStoreID = "0123456789abcdef0123456789abcdef"

func manifestSpec() *model.Spec {
	s, _ := model.NewSpec("spec", "Demo", "slot")
	s.SetWorkload(model.Workload{APIVersion: "example.io/v2", Kind: "Widget", SchemaFingerprint: "abc123", Body: map[string]any{"a": "b"}})
	return s
}

func TestManifestRejectsInvalidSlotsIntervalsAndRunnerLabels(t *testing.T) {
	for _, slot := range []string{".", "..", "slash/path", "unicode-é", string(make([]byte, 65))} {
		spec, _ := model.NewSpec("spec", "Demo", slot)
		spec.SetWorkload(manifestSpec().Workload())
		if _, err := wire.SpecManifest(spec, testStoreID); err == nil {
			t.Fatalf("invalid slot %q accepted", slot)
		}
	}
	for _, label := range []map[string]string{{"bad/prefix/key": "value"}, {"Upper.io/key": "value"}, {"key": "bad value"}, {"-bad": "value"}} {
		spec := manifestSpec()
		spec.SetRunnerLabels(label)
		if _, err := wire.SpecManifest(spec, testStoreID); err == nil {
			t.Fatalf("invalid label accepted: %v", label)
		}
	}
	for _, interval := range []int64{-1, 100} {
		spec := manifestSpec()
		spec.SetIntervalMs(interval)
		if _, err := wire.SpecManifest(spec, testStoreID); err == nil {
			t.Fatalf("never interval %d accepted", interval)
		}
	}
	spec := manifestSpec()
	spec.SetTimeoutMs(0)
	if _, err := wire.SpecManifest(spec, testStoreID); err == nil {
		t.Fatal("a zero timeout was accepted")
	}
	spec = manifestSpec()
	spec.SetRunnerLabels(map[string]string{"example.io/Valid_Key": ""})
	if _, err := wire.SpecManifest(spec, testStoreID); err != nil {
		t.Fatal(err)
	}
}

// The manifest a deploy stores carries the label of its store, and only a store
// ID of 32 lowercase hex characters makes one. The REST preview of a spec, which
// knows no store, shows the manifest without it.
func TestSpecManifestLabelsTheStore(t *testing.T) {
	m, err := wire.SpecManifest(manifestSpec(), testStoreID)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.GetMetadata().GetLabels(); len(got) != 1 || got[model.ManagedByLabel] != "podium."+testStoreID {
		t.Fatalf("labels %v, want only %s=podium.%s", got, model.ManagedByLabel, testStoreID)
	}
	for _, id := range []string{"", strings.ToUpper(testStoreID), testStoreID[1:], testStoreID + "0", "g" + testStoreID[1:]} {
		if _, err := wire.SpecManifest(manifestSpec(), id); err == nil {
			t.Errorf("store ID %q accepted", id)
		}
	}
	if preview := wire.SpecToREST(manifestSpec()).CreateSpec; len(preview) == 0 || strings.Contains(string(preview), model.ManagedByLabel) {
		t.Fatalf("REST preview %s, want the manifest without the store label", preview)
	}
}

// The manifest JSON is the SDK resource: apiVersion and kind of a Task, the
// spec's name, label and annotation, and a numeric timeout.
func TestTaskManifestJSONShape(t *testing.T) {
	spec := manifestSpec()
	m, err := wire.SpecManifest(spec, testStoreID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := wire.TaskManifestJSON(m)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["apiVersion"] != "solti.io/v1" || body["kind"] != "Task" {
		t.Fatalf("bad manifest %v", body)
	}
	metadata, _ := body["metadata"].(map[string]any)
	if metadata["name"] != wire.TaskNameForSpec(spec.ID()) {
		t.Fatalf("name %v, want %s", metadata["name"], wire.TaskNameForSpec(spec.ID()))
	}
	if labels, _ := metadata["labels"].(map[string]any); labels[model.ManagedByLabel] != "podium."+testStoreID {
		t.Fatalf("labels %v", metadata["labels"])
	}
	if annotations, _ := metadata["annotations"].(map[string]any); annotations["podium.solti.io/spec-id"] != spec.ID() {
		t.Fatalf("annotations %v", metadata["annotations"])
	}
	if _, ok := body["spec"].(map[string]any)["timeout"].(float64); !ok {
		t.Error("SDK requires numeric timeout")
	}
}
