package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/neuwcodebox/strandock/internal/protocol"
	"github.com/neuwcodebox/strandock/internal/server"
)

// Remote names, results and events may contain terminal control sequences.
// Preserve normal multi-line text but never interpret those sequences.
func terminalText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(terminalText(s)), " ")
}

func snippet(s string, limit int) string {
	r := []rune(oneLine(s))
	if len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return string(r)
}

func timestamp(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04:05 MST")
}

func printProvider(out io.Writer, indent string, p protocol.Provider) {
	state := "ready"
	if !p.Ready {
		state = "not ready"
	}
	fmt.Fprintf(out, "%s%s (%s)", indent, oneLine(p.Name), state)
	if p.Version != "" {
		fmt.Fprintf(out, " · %s", oneLine(p.Version))
	}
	fmt.Fprintln(out)
	if p.Reason != "" {
		fmt.Fprintf(out, "%s  Reason: %s\n", indent, oneLine(p.Reason))
	}
	if p.DefaultModel != "" {
		fmt.Fprintf(out, "%s  Default model: %s\n", indent, oneLine(p.DefaultModel))
	}
	if p.DefaultEffort != "" {
		fmt.Fprintf(out, "%s  Default effort: %s\n", indent, oneLine(p.DefaultEffort))
	}
	if p.PermissionPreset != "" {
		fmt.Fprintf(out, "%s  Permissions: %s\n", indent, oneLine(p.PermissionPreset))
	}
	if len(p.Capabilities) > 0 {
		fmt.Fprintf(out, "%s  Capabilities: %s\n", indent, oneLine(strings.Join(p.Capabilities, ", ")))
	}
	for _, m := range p.Models {
		fmt.Fprintf(out, "%s  - %s", indent, oneLine(m.ID))
		if m.Name != "" && m.Name != m.ID {
			fmt.Fprintf(out, " (%s)", oneLine(m.Name))
		}
		if m.ResolvedID != "" && m.ResolvedID != m.ID {
			fmt.Fprintf(out, " → %s", oneLine(m.ResolvedID))
		}
		if len(m.Efforts) > 0 {
			fmt.Fprintf(out, " [effort: %s]", oneLine(strings.Join(m.Efforts, ", ")))
		}
		fmt.Fprintln(out)
	}
}

func printWorkers(out io.Writer, workers []protocol.Worker) {
	if len(workers) == 0 {
		fmt.Fprintln(out, "No workers registered. Use strandock admin code to register one.")
		return
	}
	for i, worker := range workers {
		if i > 0 {
			fmt.Fprintln(out)
		}
		state := "offline"
		if worker.Online {
			state = "online"
			if worker.Draining {
				state = "draining"
			}
		}
		if worker.EventStorageBlocked {
			state += ", storage blocked"
		}
		fmt.Fprintf(out, "%s (%s)\n", oneLine(worker.Name), state)
		fmt.Fprintf(out, "  ID: %s\n", oneLine(worker.ID))
		if worker.Description != "" {
			fmt.Fprintf(out, "  Description: %s\n", oneLine(worker.Description))
		}
		fmt.Fprintf(out, "  Platform: %s/%s · version %s\n", oneLine(worker.OS), oneLine(worker.Arch), oneLine(worker.Version))
		fmt.Fprintf(out, "  Execution slots: %d/%d · last seen %s\n", worker.Running, worker.Slots, timestamp(worker.SeenAt))
		if worker.StorageBytes > 0 {
			fmt.Fprintf(out, "  Workspace usage: %.2f GiB\n", float64(worker.StorageBytes)/(1<<30))
		}
		if worker.Reason != "" {
			fmt.Fprintf(out, "  Reason: %s\n", oneLine(worker.Reason))
		}
		if worker.ProgressHistoryTruncated {
			fmt.Fprintln(out, "  Some progress history was truncated.")
		}
		for _, p := range worker.Providers {
			printProvider(out, "  ", p)
		}
	}
}

func printThreads(out io.Writer, v server.ListResult) {
	if len(v.Threads) == 0 {
		fmt.Fprintln(out, "No matching threads.")
		return
	}
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "THREAD ID\tSTATE\tWORKER ID\tPROVIDER\tTITLE")
	for _, th := range v.Threads {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", oneLine(th.ID), oneLine(th.State), oneLine(th.WorkerID), oneLine(th.Provider), snippet(th.Title, 90))
	}
	_ = tw.Flush()
	if v.NextCursor != "" {
		fmt.Fprintf(out, "\nNext page cursor (--after): %s\n", oneLine(v.NextCursor))
	}
}

func printThread(out io.Writer, v server.ThreadView) {
	th := v.Thread
	fmt.Fprintf(out, "%s\nThread ID: %s\nWorker ID: %s\nProvider: %s\n", oneLine(th.Title), oneLine(th.ID), oneLine(th.WorkerID), oneLine(th.Provider))
	if th.Model != "" {
		fmt.Fprintf(out, "Model: %s\n", oneLine(th.Model))
	}
	if th.Effort != "" {
		fmt.Fprintf(out, "Effort: %s\n", oneLine(th.Effort))
	}
	fmt.Fprintf(out, "Current execution ID: %s\nCurrent state: %s\n", oneLine(th.ExecutionID), oneLine(th.State))
	if th.TurnID != "" {
		fmt.Fprintf(out, "Current turn ID: %s\n", oneLine(th.TurnID))
	}
	fmt.Fprintf(out, "Workspace available: %t · background tasks active: %t\n", th.FilesAvailable, th.Background)
	state, result, reason, updated := th.State, th.Result, th.Reason, th.UpdatedAt
	if v.Execution != nil {
		if v.Execution.ID != th.ExecutionID {
			fmt.Fprintf(out, "Selected execution ID: %s\nSelected state: %s\n", oneLine(v.Execution.ID), oneLine(v.Execution.State))
		}
		state, result, reason, updated = v.Execution.State, v.Execution.Result, v.Execution.Reason, v.Execution.UpdatedAt
	}
	fmt.Fprintf(out, "Updated: %s\n", timestamp(updated))
	if result != "" {
		fmt.Fprintf(out, "\nResult (%s):\n%s\n", oneLine(state), terminalText(result))
	}
	if reason != "" {
		fmt.Fprintf(out, "\nReason: %s\n", terminalText(reason))
	}
	if th.Reason != "" && th.Reason != reason && (v.Execution == nil || v.Execution.ID == th.ExecutionID) {
		fmt.Fprintf(out, "\nThread attention: %s\n", terminalText(th.Reason))
	}
	if len(th.Questions) > 0 {
		fmt.Fprintln(out, "\nPending requests (current execution):")
		for _, q := range th.Questions {
			fmt.Fprintf(out, "  %s · %s\n    ID: %s\n", oneLine(q.Kind), oneLine(q.Method), oneLine(q.ID))
			fmt.Fprintf(out, "    Execution ID: %s\n", oneLine(q.ExecutionID))
			if q.TurnID != "" {
				fmt.Fprintf(out, "    Turn ID: %s\n", oneLine(q.TurnID))
			}
			if q.ReviewURL != "" {
				fmt.Fprintf(out, "    Review: %s\n", oneLine(q.ReviewURL))
			}
		}
	}
	if v.Notifications != nil {
		fmt.Fprintf(out, "\nNotifications: %d delivered, %d pending (%d retrying)\n", v.Notifications.Delivered, v.Notifications.Pending, v.Notifications.Retrying)
	}
	if len(v.Events) > 0 {
		fmt.Fprintln(out, "\nEvents:")
		for _, event := range v.Events {
			fmt.Fprintf(out, "  %d  %s  %s", event.Cursor, timestamp(event.At), oneLine(event.Type))
			var detail struct {
				Text   string `json:"text"`
				Reason string `json:"reason"`
				Name   string `json:"name"`
			}
			if json.Unmarshal(event.Data, &detail) == nil {
				value := detail.Reason
				if value == "" {
					value = detail.Text
				}
				if value == "" {
					value = detail.Name
				}
				if value != "" {
					fmt.Fprintf(out, " · %s", snippet(value, 160))
				}
			}
			fmt.Fprintln(out)
		}
	}
	if v.ProgressHistoryTruncated {
		fmt.Fprintln(out, "  Some progress history was truncated.")
	}
	fmt.Fprintf(out, "Event cursor (--after): %d\n", v.NextCursor)
	if len(v.Deliveries) > 0 {
		fmt.Fprintln(out, "\nNotification deliveries:")
		for _, d := range v.Deliveries {
			printDelivery(out, d.ID, d.HookID, "", d.Delivered, d.Attempts, d.Next, d.Error)
		}
	}
	if v.DeliveryNextCursor != "" {
		fmt.Fprintf(out, "Next delivery page (--delivery-after): %s\n", oneLine(v.DeliveryNextCursor))
	}
}

func printDelivery(out io.Writer, id, hook, thread string, delivered bool, attempts int, next time.Time, reason string) {
	state := "pending"
	if delivered {
		state = "delivered"
	}
	fmt.Fprintf(out, "  %s · %s · %d attempts\n    Hook: %s", oneLine(id), state, attempts, oneLine(hook))
	if thread != "" {
		fmt.Fprintf(out, " · Thread: %s", oneLine(thread))
	}
	fmt.Fprintln(out)
	if !delivered && !next.IsZero() {
		fmt.Fprintf(out, "    Next attempt: %s\n", timestamp(next))
	}
	if reason != "" {
		fmt.Fprintf(out, "    Error: %s\n", oneLine(reason))
	}
}

func renderClientResult(out io.Writer, op string, body []byte, o *clientOptions) error {
	var b strings.Builder
	decode := func(dst any) error {
		if err := json.Unmarshal(body, dst); err != nil {
			return fmt.Errorf("invalid server response: %w", err)
		}
		return nil
	}
	switch op {
	case "admin code", "admin mcp-code":
		var v struct {
			Code string `json:"code"`
		}
		if err := decode(&v); err != nil {
			return err
		}
		if v.Code == "" {
			return errors.New("server did not return a registration code")
		}
		label := "registration"
		if op == "admin mcp-code" {
			label = "MCP connection"
		}
		fmt.Fprintf(&b, "One-time %s code (valid for 15 minutes):\n%s\n", label, oneLine(v.Code))
	case "admin deliveries":
		var deliveries []server.Delivery
		if err := decode(&deliveries); err != nil {
			return err
		}
		if len(deliveries) == 0 {
			fmt.Fprintln(&b, "No notification deliveries.")
		}
		for _, d := range deliveries {
			printDelivery(&b, d.ID, d.HookID, d.Event.ThreadID, d.Delivered, d.Attempts, d.Next, d.Error)
		}
	case "thread workers":
		var workers []protocol.Worker
		if err := decode(&workers); err != nil {
			return err
		}
		printWorkers(&b, workers)
	case "thread list":
		var v server.ListResult
		if err := decode(&v); err != nil {
			return err
		}
		printThreads(&b, v)
	case "thread read":
		var v server.ThreadView
		if err := decode(&v); err != nil {
			return err
		}
		if v.Thread.ID == "" {
			return errors.New("server did not return a thread")
		}
		printThread(&b, v)
	case "thread start", "thread resume":
		var v server.StartResult
		if err := decode(&v); err != nil {
			return err
		}
		if v.ThreadID == "" || v.ExecutionID == "" || v.State == "" {
			return errors.New("server did not return thread and execution status")
		}
		fmt.Fprintf(&b, "Thread ID: %s\nExecution ID: %s\nState: %s\n", oneLine(v.ThreadID), oneLine(v.ExecutionID), oneLine(v.State))
		fmt.Fprintln(&b, "Use strandock thread read --id THREAD_ID to check progress.")
	case "admin revoke", "admin hook", "admin approve", "thread answer", "thread steer", "thread interrupt", "thread request-file":
		var v struct {
			Accepted bool   `json:"accepted"`
			Revoked  bool   `json:"revoked"`
			ID       string `json:"id"`
		}
		if err := decode(&v); err != nil {
			return err
		}
		switch op {
		case "admin revoke":
			if !v.Revoked {
				return errors.New("server did not confirm revocation")
			}
			fmt.Fprintf(&b, "Worker %s revoked.\n", oneLine(o.id))
		case "admin hook":
			if v.ID == "" {
				return errors.New("server did not confirm webhook registration")
			}
			fmt.Fprintf(&b, "Notification target %s saved.\n", oneLine(v.ID))
		default:
			if !v.Accepted {
				return errors.New("server did not accept the request")
			}
			if op == "thread request-file" {
				fmt.Fprintf(&b, "Artifact request accepted.\nArtifact ID: %s\nUse strandock thread read-file --id ARTIFACT_ID to retrieve it when ready.\n", oneLine(o.requestID))
			} else {
				fmt.Fprintln(&b, "Request accepted. Check the thread for the provider's outcome.")
			}
		}
	default:
		return errors.New("unsupported response format")
	}
	_, err := io.WriteString(out, b.String())
	return err
}

func renderArtifact(out io.Writer, body []byte, raw bool, output string) error {
	var event protocol.Event
	if err := json.Unmarshal(body, &event); err != nil {
		return fmt.Errorf("invalid artifact response: %w", err)
	}
	var data struct {
		Name   string `json:"name"`
		Data   []byte `json:"data"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(event.Data, &data); err != nil {
		return fmt.Errorf("invalid artifact contents: %w", err)
	}
	if raw {
		if _, err := out.Write(body); err != nil {
			return err
		}
	}
	if event.Type == "thread.artifact_failed" {
		return fmt.Errorf("artifact retrieval failed: %s", terminalText(data.Reason))
	}
	if event.Type != "thread.artifact_ready" || data.Name == "" {
		return errors.New("server did not return a completed artifact")
	}
	if raw {
		return nil
	}
	if output != "" {
		if err := saveArtifact(output, data.Data); err != nil {
			return err
		}
		_, err := fmt.Fprintf(out, "Saved %s (%d bytes) to %s.\n", oneLine(data.Name), len(data.Data), oneLine(output))
		return err
	}
	if !utf8.Valid(data.Data) || strings.IndexFunc(string(data.Data), func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	}) >= 0 {
		_, err := fmt.Fprintf(out, "Artifact: %s (%d bytes). Use --output to save the binary contents.\n", oneLine(data.Name), len(data.Data))
		return err
	}
	// Contents are displayed as readable text. --output preserves the exact
	// bytes, including line endings and any non-printable characters.
	_, err := fmt.Fprintf(out, "Artifact: %s (%d bytes)\n%s\n", oneLine(data.Name), len(data.Data), terminalText(string(data.Data)))
	return err
}

func saveArtifact(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("create artifact output: %w", err)
	}
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return fmt.Errorf("write artifact output (partial file may remain): %w", errors.Join(err, closeErr))
	}
	return nil
}
