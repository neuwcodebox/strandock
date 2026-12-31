package protocol

import (
	"encoding/json"
	"errors"
)

// MaxWorkerStatusBytes bounds each frequently persisted heartbeat independently
// from large execution events and command payloads.
const MaxWorkerStatusBytes = 128 << 10

func ValidateWorkerStatus(w Worker) error {
	// Match registration identity limits. Empty optional status fields are
	// valid during bootstrap, but a full report must remain bounded.
	if len(w.ID) > 128 || len(w.Name) > 80 || len(w.Description) > 1000 ||
		len(w.OS) > 32 || len(w.Arch) > 32 || len(w.Version) > 128 || len(w.Reason) > 4096 ||
		w.Slots < 0 || w.Slots > MaxWorkerSlots || w.Running < 0 || w.Running > w.Slots+EmergencyCleanupSlots || w.StorageBytes < 0 ||
		len(w.Providers) > 16 {
		return errors.New("worker status exceeds limits")
	}
	for _, p := range w.Providers {
		if len(p.Name) > 128 || len(p.Version) > 128 || len(p.Reason) > 4096 ||
			len(p.DefaultModel) > 512 || len(p.DefaultEffort) > 64 || len(p.PermissionPreset) > 64 ||
			len(p.Capabilities) > 64 || len(p.Models) > 256 {
			return errors.New("worker provider status exceeds limits")
		}
		for _, capability := range p.Capabilities {
			if len(capability) > 128 {
				return errors.New("worker provider capability exceeds limits")
			}
		}
		for _, m := range p.Models {
			if len(m.ID) > 512 || len(m.ResolvedID) > 512 || len(m.Name) > 512 || len(m.Efforts) > 16 {
				return errors.New("worker model catalog exceeds limits")
			}
			for _, effort := range m.Efforts {
				if len(effort) > 64 {
					return errors.New("worker model effort exceeds limits")
				}
			}
		}
	}
	payload, err := json.Marshal(w)
	if err != nil || len(payload) > MaxWorkerStatusBytes {
		return errors.New("serialized worker status exceeds limits")
	}
	return nil
}
