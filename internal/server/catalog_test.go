package server

import (
	"github.com/neuwcodebox/strandock/internal/protocol"
	"reflect"
	"testing"
)

func TestLatestModelsPreserveDefaultsUnknownAndDistinctOptions(t *testing.T) {
	p := protocol.Provider{Name: "codex", DefaultModel: "gpt-6-sol", Models: []protocol.Model{
		{ID: "gpt-6.3-astra", Efforts: []string{"low", "medium", "high", "persistent"}},
		{ID: "gpt-6.2-astra", Efforts: []string{"low", "medium", "high"}},
		{ID: "gpt-6.1-astra", Efforts: []string{"low", "ultra"}},
		{ID: "gpt-6.2-sol", Efforts: []string{"medium", "high"}},
		{ID: "gpt-6-sol", Efforts: []string{"medium"}},
		{ID: "gpt-6.2-luna", Efforts: []string{"low"}},
		{ID: "gpt-6.10-luna", Efforts: []string{"low"}},
		{ID: "gpt-6.1-terra"},
		{ID: "custom"},
		{ID: "gpt-6.3-astra-2026-12-01"},
	}}
	ids := func(models []protocol.Model) []string {
		var out []string
		for _, m := range models {
			out = append(out, m.ID)
		}
		return out
	}
	expected := []string{"gpt-6.3-astra", "gpt-6.1-astra", "gpt-6.2-sol", "gpt-6-sol", "gpt-6.10-luna", "gpt-6.1-terra", "custom", "gpt-6.3-astra-2026-12-01"}
	if got := ids(latestModels(p)); !reflect.DeepEqual(got, expected) {
		t.Fatalf("catalog: %v", got)
	}
	if len(p.Models) != 10 {
		t.Fatal("worker's actual catalog changed")
	}
	p.Name = "unknown"
	if len(latestModels(p)) != len(p.Models) {
		t.Fatal("unknown provider compressed")
	}
}
