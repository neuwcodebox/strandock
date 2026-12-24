package worker

import (
	"errors"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/provider"
	"github.com/neuwcodebox/strandock/internal/store"
)

// The boolean is an accepted or pending execution stop. A nonempty separate
// Turn binding denotes a provisional stop whose native identity must still
// be verified before interruption. An accepted execution stop has no binding.
func readCancellation(t *store.Tx, execution string) (requested bool, expected string, err error) {
	if err = t.Get("cancelled", execution, &requested); errors.Is(err, store.ErrNotFound) {
		return false, "", nil
	} else if err != nil || !requested {
		return
	}
	if err = t.Get("cancel_turn", execution, &expected); errors.Is(err, store.ErrNotFound) {
		err = nil
	}
	return
}

func validateCancellationTurn(t *store.Tx, cmd protocol.Command) error {
	if cmd.Control.TurnID == "" {
		return nil
	}
	var loc localThread
	if err := t.Get("local_threads", cmd.Thread.ID, &loc); errors.Is(err, store.ErrNotFound) {
		return provider.ErrTurnChanged
	} else if err != nil {
		return err
	}
	if loc.Thread.ExecutionID != cmd.ExecutionID || loc.Thread.TurnID != cmd.Control.TurnID {
		return provider.ErrTurnChanged
	}
	return nil
}

func persistCancellation(t *store.Tx, cmd protocol.Command, provisional bool) error {
	if err := validateCancellationTurn(t, cmd); err != nil {
		return err
	}
	requested, expected, err := readCancellation(t, cmd.ExecutionID)
	if err != nil {
		return err
	}
	if requested && expected == "" {
		return nil
	} // never downgrade an accepted stop
	if err := t.Put("cancelled", cmd.ExecutionID, true); err != nil {
		return err
	}
	if provisional && cmd.Control.TurnID != "" {
		return t.Put("cancel_turn", cmd.ExecutionID, cmd.Control.TurnID)
	}
	return t.Delete("cancel_turn", cmd.ExecutionID)
}

func acceptRecoveredCancellation(t *store.Tx, execution, expected string) error {
	requested, actual, err := readCancellation(t, execution)
	if err != nil {
		return err
	}
	if !requested || (actual != "" && actual != expected) {
		return provider.ErrTurnChanged
	}
	return t.Delete("cancel_turn", execution)
}

func discardConditionalCancellation(t *store.Tx, execution, expected string) (bool, error) {
	requested, actual, err := readCancellation(t, execution)
	if err != nil {
		return false, err
	}
	if !requested || expected == "" || actual != expected {
		return false, nil
	}
	if err = t.Delete("cancel_turn", execution); err != nil {
		return false, err
	}
	return true, t.Delete("cancelled", execution)
}
