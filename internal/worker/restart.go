package worker

import (
	"os"
	"path/filepath"
	"reflect"

	"github.com/neuwcodebox/strandock/internal/config"
)

// Called by the scheduler before admitting more work. Existing sessions and
// their controls remain live until they finish; queued work stays durable.
func (w *Worker) checkRestart(home string) bool {
	if home == "" {
		return false
	}
	request := filepath.Join(home, config.RestartRequest)
	_, requestErr := os.Stat(request)
	next, err := config.Load(home)
	if err != nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if requestErr == nil || !reflect.DeepEqual(next, w.cfg) {
		w.restarting = true
	}
	if !w.restarting || w.update != nil || len(w.live)+len(w.controls) != 0 {
		return false
	}
	if err := os.Remove(request); err != nil && !os.IsNotExist(err) {
		w.log.Warn("restart request could not be cleared", "error", err)
		return false
	}
	w.restartReady = true
	return true
}
