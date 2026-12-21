package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
	typesv2 "github.com/elasticclaw/elasticclaw/pkg/types/v2"
)

func openTestBridgeControlStore(t *testing.T) *bridgeControlStore {
	t.Helper()
	store, err := openBridgeControlStore(filepath.Join(t.TempDir(), "control.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.close() })
	return store
}

// newTestControlSupervisor joins the supervisor's task goroutines before the
// store closes: they keep writing to it after the terminal event a test waits
// for. Its cleanup is registered after the store's, so it runs first.
func newTestControlSupervisor(t *testing.T, store *bridgeControlStore) *controlSupervisor {
	t.Helper()
	supervisor := newControlSupervisor(context.Background(), "ws://invalid", "claw", "token", bridgeRegistration(true), store)
	t.Cleanup(func() {
		if !supervisor.close(30 * time.Second) {
			t.Error("control supervisor tasks still running at cleanup")
		}
	})
	return supervisor
}

func TestControlSupervisorCloseJoinsTasksAndRefusesNewOnes(t *testing.T) {
	supervisor := newControlSupervisor(context.Background(), "ws://invalid", "claw", "token",
		bridgeRegistration(true), openTestBridgeControlStore(t))
	finished := false
	if !supervisor.goTask(func() {
		<-supervisor.ctx.Done()
		finished = true
	}) {
		t.Fatal("open supervisor refused a task")
	}
	if !supervisor.close(5 * time.Second) {
		t.Fatal("close did not join the cancelled task")
	}
	if !finished {
		t.Fatal("close returned before the task goroutine finished")
	}
	if supervisor.goTask(func() { t.Error("task ran after close") }) {
		t.Fatal("closed supervisor accepted a task")
	}
}

func TestBridgeControlStoreDurablyDeduplicatesInboxAndReplaysOutbox(t *testing.T) {
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-1", AttemptID: "attempt-1"}
	version := uint64(3)
	incoming := typesv2.ControlEnvelope{ProtocolVersion: typesv2.ControlProtocolVersion,
		MessageID: "assign-1", Kind: typesv2.MessageAgentTaskAssign, RunID: binding.RunID,
		AttemptID: binding.AttemptID, TaskID: "task-1", ExpectedStateVersion: &version}
	duplicate, err := store.recordIncoming(incoming)
	if err != nil || duplicate {
		t.Fatalf("first incoming duplicate=%v err=%v", duplicate, err)
	}
	duplicate, err = store.recordIncoming(incoming)
	if err != nil || !duplicate {
		t.Fatalf("second incoming duplicate=%v err=%v", duplicate, err)
	}

	outgoing := typesv2.ControlEnvelope{ProtocolVersion: typesv2.ControlProtocolVersion,
		MessageID: "plan-1", Kind: typesv2.MessagePlanSubmitted, RunID: binding.RunID,
		AttemptID: binding.AttemptID, ExpectedStateVersion: &version, Payload: []byte(`{"plan":{"summary":"safe"}}`)}
	if err := store.enqueue(outgoing); err != nil {
		t.Fatal(err)
	}
	ready, err := store.ready(binding, 10)
	if err != nil || len(ready) != 1 || ready[0].MessageID != outgoing.MessageID {
		t.Fatalf("ready = %#v, err=%v", ready, err)
	}
	if err := store.markSent(outgoing.MessageID); err != nil {
		t.Fatal(err)
	}
	if err := store.acknowledge(typesv2.ControlReceipt{MessageID: outgoing.MessageID,
		Disposition: typesv2.DispositionAccepted, StateVersion: version}); err != nil {
		t.Fatal(err)
	}
	ready, err = store.ready(binding, 10)
	if err != nil || len(ready) != 0 {
		t.Fatalf("ready after receipt = %#v, err=%v", ready, err)
	}
}

func TestLocalControlEndpointBuildsBoundTypedEnvelope(t *testing.T) {
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-local", AttemptID: "attempt-local"}
	supervisor := newTestControlSupervisor(t, store)
	supervisor.binding = &binding
	// A disconnected control socket still journals commands and returns pending
	// immediately; connected commands are covered by TestLocalControlEndpointWaitsForReceipt.
	supervisor.connected = false
	supervisor.snapshot = &typesv2.WorkflowSnapshot{RunID: binding.RunID, AttemptID: binding.AttemptID,
		State: "planning", StateVersion: 7, CurrentTask: &typesv2.AgentTask{ID: "task-local"}}

	req := httptest.NewRequest(http.MethodPost, localControlPath,
		bytes.NewBufferString(`{"kind":"plan.submitted","payload":{"plan":{"summary":"ready"}}}`))
	recorder := httptest.NewRecorder()
	supervisor.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	ready, err := store.ready(binding, 10)
	if err != nil || len(ready) != 1 {
		t.Fatalf("ready = %#v, err=%v", ready, err)
	}
	if ready[0].RunID != binding.RunID || ready[0].AttemptID != binding.AttemptID ||
		ready[0].TaskID != "task-local" || ready[0].ExpectedStateVersion == nil || *ready[0].ExpectedStateVersion != 7 {
		t.Fatalf("envelope = %#v", ready[0])
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(ready[0].Payload, &payload); err != nil || payload["plan"] == nil {
		t.Fatalf("payload = %#v, err=%v", payload, err)
	}

	bad := httptest.NewRequest(http.MethodPost, localControlPath,
		bytes.NewBufferString(`{"kind":"conversation.message","payload":{}}`))
	badRecorder := httptest.NewRecorder()
	supervisor.ServeHTTP(badRecorder, bad)
	if badRecorder.Code != http.StatusBadRequest {
		t.Fatalf("conversation control status = %d, body = %s", badRecorder.Code, badRecorder.Body.String())
	}
}

func TestLocalControlEndpointWaitsForReceipt(t *testing.T) {
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-receipt", AttemptID: "attempt-receipt"}
	supervisor := newTestControlSupervisor(t, store)
	supervisor.binding = &binding
	supervisor.connected = true
	supervisor.snapshot = &typesv2.WorkflowSnapshot{RunID: binding.RunID, AttemptID: binding.AttemptID, StateVersion: 2}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		recorder := httptest.NewRecorder()
		supervisor.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, localControlPath,
			bytes.NewBufferString(`{"kind":"plan.submitted","payload":{"plan":{"summary":"ready"}}}`)))
		done <- recorder
	}()
	deadline := time.Now().Add(time.Second)
	var messageID string
	for messageID == "" && time.Now().Before(deadline) {
		ready, err := store.ready(binding, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(ready) > 0 {
			messageID = ready[0].MessageID
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if messageID == "" {
		t.Fatal("local command was not queued")
	}
	if err := store.acknowledge(typesv2.ControlReceipt{MessageID: messageID,
		Disposition: typesv2.DispositionAccepted, StateVersion: 3}); err != nil {
		t.Fatal(err)
	}
	select {
	case recorder := <-done:
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), string(typesv2.DispositionAccepted)) {
			t.Fatalf("status/body = %d/%s", recorder.Code, recorder.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("local control request did not return after receipt")
	}
}

func TestBridgeRegistrationOnlyAdvertisesControlWhenDurableStoreIsAvailable(t *testing.T) {
	legacy := bridgeRegistration(false)
	if !legacy.SupportsProtocol(typesv2.ProtocolConversationV1) || legacy.SupportsProtocol(typesv2.ProtocolControlV2) {
		t.Fatalf("legacy registration = %#v", legacy)
	}
	control := bridgeRegistration(true)
	if !control.SupportsProtocol(typesv2.ProtocolConversationV1) || !control.SupportsProtocol(typesv2.ProtocolControlV2) {
		t.Fatalf("control registration = %#v", control)
	}
}

func TestTaskLifecyclePayloadUsesAgentOwnedNamespace(t *testing.T) {
	payload := taskLifecyclePayload(map[string]interface{}{"gateway_turn_completed": true})
	if payload["task"] == nil || payload["execution"] != nil || len(payload) != 1 {
		t.Fatalf("task lifecycle payload = %#v", payload)
	}
}

func TestOldTaskCleanupCannotRemoveReplacementCancellation(t *testing.T) {
	supervisor := newTestControlSupervisor(t, openTestBridgeControlStore(t))
	oldCancelled := make(chan struct{})
	oldCancellation := supervisor.registerTaskCancellation("task-reused", func() { close(oldCancelled) })
	newCancelled := make(chan struct{})
	newCancellation := supervisor.registerTaskCancellation("task-reused", func() { close(newCancelled) })

	supervisor.unregisterTaskCancellation("task-reused", oldCancellation)
	supervisor.cancelTask("task-reused")

	select {
	case <-newCancelled:
	default:
		t.Fatal("replacement task cancellation was removed by old task cleanup")
	}
	select {
	case <-oldCancelled:
		t.Fatal("cancelling the replacement task cancelled the old task")
	default:
	}
	supervisor.unregisterTaskCancellation("task-reused", newCancellation)
}

func TestTaskCancellationIsRegisteredBeforeExecutionStarts(t *testing.T) {
	supervisor := newTestControlSupervisor(t, openTestBridgeControlStore(t))
	task := typesv2.AgentTask{ID: "task-immediate-cancel", Deadline: time.Now().Add(time.Minute)}
	taskCtx, cancel, activeCancellation := supervisor.prepareTaskExecution(context.Background(), task)
	defer cancel()
	defer supervisor.unregisterTaskCancellation("task-immediate-cancel", activeCancellation)

	// This is the ordering used by startTask: registration occurs on the reader
	// goroutine before execution is launched and before it can read a cancel.
	supervisor.cancelTask("task-immediate-cancel")
	select {
	case <-taskCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("immediate cancellation did not reach the registered task")
	}
}

func TestTerminalTaskClearsBridgeSnapshotIdentity(t *testing.T) {
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-terminal", AttemptID: "attempt-terminal"}
	supervisor := newTestControlSupervisor(t, store)
	supervisor.binding = &binding
	supervisor.snapshot = &typesv2.WorkflowSnapshot{RunID: binding.RunID, AttemptID: binding.AttemptID,
		State: "building", StateVersion: 3, CurrentTask: &typesv2.AgentTask{ID: "task-terminal"}}

	supervisor.clearTaskSnapshot(binding, "task-terminal")
	if supervisor.snapshot.CurrentTask != nil {
		t.Fatalf("snapshot current task = %#v", supervisor.snapshot.CurrentTask)
	}
	stored, found, err := store.snapshot(binding)
	if err != nil || !found || stored.CurrentTask != nil {
		t.Fatalf("stored snapshot = %#v, found=%v, err=%v", stored, found, err)
	}
}

func TestBridgeRejectsTaskAssignmentOlderThanAuthoritativeSnapshot(t *testing.T) {
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-stale-task", AttemptID: "attempt-stale-task"}
	supervisor := newTestControlSupervisor(t, store)
	supervisor.binding = &binding
	supervisor.snapshot = &typesv2.WorkflowSnapshot{RunID: binding.RunID, AttemptID: binding.AttemptID, StateVersion: 7}
	task := typesv2.AgentTask{ID: "task-stale", RunID: binding.RunID, AttemptID: binding.AttemptID,
		State: "building", StateVersion: 6, Status: typesv2.AgentTaskAssigned, Instructions: "obsolete work"}
	payload, _ := json.Marshal(task)
	version := uint64(6)
	envelope := typesv2.ControlEnvelope{ProtocolVersion: typesv2.ControlProtocolVersion,
		MessageID: "assign-stale", Kind: typesv2.MessageAgentTaskAssign, RunID: binding.RunID,
		AttemptID: binding.AttemptID, TaskID: task.ID, ExpectedStateVersion: &version, Payload: payload}
	if _, _, err := supervisor.acceptHubEnvelope(context.Background(), binding, envelope); err == nil || !strings.Contains(err.Error(), "older") {
		t.Fatalf("stale assignment error = %v", err)
	}
	accepted, err := store.incomingByStatus(binding, "accepted")
	if err != nil || len(accepted) != 0 {
		t.Fatalf("stale assignment was journaled: %#v, err=%v", accepted, err)
	}
}

func TestWorkflowV2TaskPromptUsesTypedToolAndNotTranscriptMarkers(t *testing.T) {
	prompt := workflowV2TaskPrompt(typesv2.AgentTask{ID: "task-1", State: "building", Instructions: "Implement it."})
	if !strings.Contains(prompt, "claw-bridge control") || !strings.Contains(prompt, "never through phrases") {
		t.Fatalf("prompt = %q", prompt)
	}
	for _, marker := range []string{"[DONE]", "[READY_TO_COMMIT]"} {
		if strings.Contains(prompt, marker) {
			t.Fatalf("prompt contains transcript marker %q", marker)
		}
	}
}

func TestBridgeControlSnapshotPersistsAcrossProcessRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.sqlite")
	first, err := openBridgeControlStore(path)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := typesv2.WorkflowSnapshot{RunID: "run-restart", AttemptID: "attempt-restart",
		State: "building", StateVersion: 11}
	if err := first.saveSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := first.close(); err != nil {
		t.Fatal(err)
	}
	second, err := openBridgeControlStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.close()
	loaded, found, err := second.snapshot(workflowControlBinding{RunID: snapshot.RunID, AttemptID: snapshot.AttemptID})
	if err != nil || !found || loaded.StateVersion != snapshot.StateVersion || loaded.State != snapshot.State {
		t.Fatalf("loaded = %#v, found=%v, err=%v", loaded, found, err)
	}
}

func TestBridgeControlOutboxRetryUsesStableMessageIdentity(t *testing.T) {
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-retry", AttemptID: "attempt-retry"}
	envelope := typesv2.ControlEnvelope{ProtocolVersion: typesv2.ControlProtocolVersion,
		MessageID: "stable-message", Kind: typesv2.MessageHelpRequested,
		RunID: binding.RunID, AttemptID: binding.AttemptID, SentAt: time.Now().UTC()}
	if err := store.enqueue(envelope); err != nil {
		t.Fatal(err)
	}
	if err := store.enqueue(envelope); err != nil {
		t.Fatal(err)
	}
	ready, err := store.ready(binding, 10)
	if err != nil || len(ready) != 1 || ready[0].MessageID != envelope.MessageID {
		t.Fatalf("ready = %#v, err=%v", ready, err)
	}
}

// Incident 2026-11-12: a repair turn whose reasoning ate the whole output
// budget ended with livenessState=abandoned and was still reported as
// agent.task.completed, so the workflow moved on to validate.
func TestAgentTaskWithUndeliverableTurnReportsFailed(t *testing.T) {
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-undeliverable", AttemptID: "attempt-undeliverable"}
	supervisor := newTestControlSupervisor(t, store)
	supervisor.binding = &binding
	supervisor.snapshot = &typesv2.WorkflowSnapshot{RunID: binding.RunID, AttemptID: binding.AttemptID, StateVersion: 4}
	gs := startLifecycleEndGateway(t, map[string]interface{}{"phase": "end", "livenessState": "abandoned", "replayInvalid": true})
	gs.ready = true
	supervisor.setGatewaySession(gs)

	task := typesv2.AgentTask{ID: "task-repair", RunID: binding.RunID, AttemptID: binding.AttemptID,
		State: "repair", StateVersion: 4, Status: typesv2.AgentTaskAssigned, Instructions: "Fix the build.",
		Deadline: time.Now().Add(time.Minute)}
	payload, _ := json.Marshal(task)
	version := task.StateVersion
	envelope := typesv2.ControlEnvelope{ProtocolVersion: typesv2.ControlProtocolVersion,
		MessageID: "assign-repair", Kind: typesv2.MessageAgentTaskAssign, RunID: binding.RunID,
		AttemptID: binding.AttemptID, TaskID: task.ID, ExpectedStateVersion: &version, Payload: payload}
	if _, accepted, err := supervisor.acceptHubEnvelope(context.Background(), binding, envelope); err != nil || accepted == nil {
		t.Fatalf("accept assignment: task=%#v err=%v", accepted, err)
	}
	supervisor.startTask(context.Background(), binding, envelope.MessageID, task)

	var terminal *typesv2.ControlEnvelope
	for deadline := time.Now().Add(5 * time.Second); terminal == nil && time.Now().Before(deadline); {
		ready, err := store.ready(binding, 10)
		if err != nil {
			t.Fatal(err)
		}
		for i := range ready {
			if ready[i].Kind == typesv2.MessageAgentTaskCompleted || ready[i].Kind == typesv2.MessageAgentTaskFailed {
				terminal = &ready[i]
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if terminal == nil || terminal.Kind != typesv2.MessageAgentTaskFailed {
		t.Fatalf("terminal task event = %#v, want agent.task.failed", terminal)
	}
	var result struct {
		Task struct {
			Error string `json:"error"`
		} `json:"task"`
	}
	if err := json.Unmarshal(terminal.Payload, &result); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Task.Error, "without a deliverable answer: livenessState=abandoned") {
		t.Fatalf("failure reason = %q", result.Task.Error)
	}
}

func TestAgentTaskForwardsActivityToHub(t *testing.T) {
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-activity", AttemptID: "attempt-activity"}
	supervisor := newTestControlSupervisor(t, store)
	supervisor.binding = &binding
	supervisor.snapshot = &typesv2.WorkflowSnapshot{RunID: binding.RunID, AttemptID: binding.AttemptID, StateVersion: 4}
	gs := startLifecycleEndGateway(t, map[string]interface{}{"phase": "end", "livenessState": "working", "stopReason": "stop"})
	gs.ready = true
	supervisor.setGatewaySession(gs)
	activities := make(chan agentActivity, 16)
	supervisor.setActivitySink(func(activity agentActivity) { activities <- activity })

	task := typesv2.AgentTask{ID: "task-activity", RunID: binding.RunID, AttemptID: binding.AttemptID,
		State: "repair", StateVersion: 4, Status: typesv2.AgentTaskAssigned, Instructions: "Fix the build.",
		Deadline: time.Now().Add(time.Minute)}
	payload, _ := json.Marshal(task)
	version := task.StateVersion
	envelope := typesv2.ControlEnvelope{ProtocolVersion: typesv2.ControlProtocolVersion,
		MessageID: "assign-activity", Kind: typesv2.MessageAgentTaskAssign, RunID: binding.RunID,
		AttemptID: binding.AttemptID, TaskID: task.ID, ExpectedStateVersion: &version, Payload: payload}
	if _, accepted, err := supervisor.acceptHubEnvelope(context.Background(), binding, envelope); err != nil || accepted == nil {
		t.Fatalf("accept assignment: task=%#v err=%v", accepted, err)
	}
	supervisor.startTask(context.Background(), binding, envelope.MessageID, task)

	select {
	case activity := <-activities:
		if activity.Kind != "model_started" {
			t.Fatalf("first activity = %#v, want model_started", activity)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("task activity never reached the hub sink")
	}

	// Wait for the terminal event. The task goroutine still writes to the store
	// after emitting it; newTestControlSupervisor joins it before the store closes.
	for deadline := time.Now().Add(5 * time.Second); ; {
		ready, err := store.ready(binding, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range ready {
			if event.Kind == typesv2.MessageAgentTaskCompleted || event.Kind == typesv2.MessageAgentTaskFailed {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("task never reached a terminal event")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestBridgeRegistrationAdvertisesSessionModel(t *testing.T) {
	legacy := bridgeRegistration(false)
	control := bridgeRegistration(true)
	for name, registration := range map[string]typesv2.BridgeRegistration{"legacy": legacy, "control": control} {
		if !slices.Contains(registration.Capabilities, types.CapabilitySessionModel) {
			t.Fatalf("%s registration capabilities = %v, want %q", name, registration.Capabilities, types.CapabilitySessionModel)
		}
	}
	if !slices.Equal(legacy.Protocols, []string{typesv2.ProtocolConversationV1}) ||
		!slices.Equal(control.Protocols, []string{typesv2.ProtocolConversationV1, typesv2.ProtocolControlV2}) {
		t.Fatalf("protocols changed: legacy=%v control=%v", legacy.Protocols, control.Protocols)
	}
	for _, capability := range []string{"workflow.snapshot", "agent.task", "delivery.manifest", "local.control"} {
		if !slices.Contains(control.Capabilities, capability) {
			t.Fatalf("control registration lost %q: %v", capability, control.Capabilities)
		}
		if slices.Contains(legacy.Capabilities, capability) {
			t.Fatalf("legacy registration advertises control capability %q", capability)
		}
	}
	if err := typesv2.ValidateBridgeForWorkflow("2", legacy); err == nil {
		t.Fatal("legacy registration accepted for a v2 workflow")
	}
	if err := typesv2.ValidateBridgeForWorkflow("2", control); err != nil {
		t.Fatalf("control registration rejected for a v2 workflow: %v", err)
	}
}

// startControlTask assigns one agent task to a supervisor driving gs and
// returns the store holding its lifecycle events.
func startControlTask(t *testing.T, gs *gatewaySession, taskID string) (*bridgeControlStore, workflowControlBinding) {
	t.Helper()
	store := openTestBridgeControlStore(t)
	binding := workflowControlBinding{RunID: "run-" + taskID, AttemptID: "attempt-" + taskID}
	supervisor := newControlSupervisor(context.Background(), "ws://invalid", "claw", "token", bridgeRegistration(true), store)
	supervisor.binding = &binding
	supervisor.snapshot = &typesv2.WorkflowSnapshot{RunID: binding.RunID, AttemptID: binding.AttemptID, StateVersion: 4}
	supervisor.setGatewaySession(gs)
	task := typesv2.AgentTask{ID: taskID, RunID: binding.RunID, AttemptID: binding.AttemptID,
		State: "research", StateVersion: 4, Status: typesv2.AgentTaskAssigned, Instructions: "Research it.",
		Deadline: time.Now().Add(time.Minute)}
	payload, _ := json.Marshal(task)
	version := task.StateVersion
	envelope := typesv2.ControlEnvelope{ProtocolVersion: typesv2.ControlProtocolVersion,
		MessageID: "assign-" + taskID, Kind: typesv2.MessageAgentTaskAssign, RunID: binding.RunID,
		AttemptID: binding.AttemptID, TaskID: task.ID, ExpectedStateVersion: &version, Payload: payload}
	if _, accepted, err := supervisor.acceptHubEnvelope(context.Background(), binding, envelope); err != nil || accepted == nil {
		t.Fatalf("accept assignment: task=%#v err=%v", accepted, err)
	}
	supervisor.startTask(context.Background(), binding, envelope.MessageID, task)
	return store, binding
}

// awaitTaskEvents polls the outbox until an event of kind is present and
// returns every event kind so far.
func awaitTaskEvents(t *testing.T, store *bridgeControlStore, binding workflowControlBinding, kinds ...typesv2.ControlMessageKind) []typesv2.ControlMessageKind {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		ready, err := store.ready(binding, 100)
		if err != nil {
			t.Fatal(err)
		}
		var seen []typesv2.ControlMessageKind
		found := false
		for _, event := range ready {
			seen = append(seen, event.Kind)
			found = found || slices.Contains(kinds, event.Kind)
		}
		if found {
			return seen
		}
	}
	t.Fatalf("task never emitted %v", kinds)
	return nil
}

func countKind(kinds []typesv2.ControlMessageKind, kind typesv2.ControlMessageKind) int {
	n := 0
	for _, k := range kinds {
		if k == kind {
			n++
		}
	}
	return n
}

// T-B1.24
func TestExecuteTaskUsesTurnFallback(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	fg := newFakeGateway(t)
	fg.on("sessions.send", gwStep{turnError: unknownGPT4}, gwStep{reply: "task done"})
	gs, acks, gen := armedSession(t, fg)
	store, binding := startControlTask(t, gs, "task-fallback")

	kinds := awaitTaskEvents(t, store, binding, typesv2.MessageAgentTaskCompleted, typesv2.MessageAgentTaskFailed)
	if countKind(kinds, typesv2.MessageAgentTaskCompleted) != 1 || countKind(kinds, typesv2.MessageAgentTaskFailed) != 0 {
		t.Fatalf("task events = %v, want exactly one agent.task.completed and no failure", kinds)
	}
	fg.assertMethods(t, "sessions.patch", "sessions.send", "sessions.patch", "sessions.send")
	if got := acks.all(); len(got) != 1 || got[0].Source != types.SessionModelSourceTurn || !got[0].FellBack || got[0].Generation != gen {
		t.Fatalf("acks = %+v, want one turn fallback", got)
	}
}

// T-B1.26
func TestExecuteTaskWaitsForSessionModelBarrier(t *testing.T) {
	t.Run("pending switch", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		release := make(chan struct{})
		fg.on("sessions.patch", gwStep{release: release})
		gs := fg.dial(t, "session-1")
		hub := startHubLoop(t, gs, &msgQueue{})
		gen := testGeneration()

		// The reset queues behind a slow switch without holding a session
		// lock, so only the barrier holds the task back.
		hub.send(t, "session_model", hubModelPayload(modelGPT55, gen))
		hub.send(t, "session_model", hubModelPayload("", gen+1))
		fg.waitFor(t, "sessions.patch", 1)
		// The pong proves the bridge read loop handled both frames.
		pingCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := hub.conn.Ping(pingCtx); err != nil {
			t.Fatal(err)
		}

		store, binding := startControlTask(t, gs, "task-barrier")
		awaitTaskEvents(t, store, binding, typesv2.MessageAgentTaskStarted)
		// Give a task that ignored the barrier time to reach the gateway.
		time.Sleep(100 * time.Millisecond)
		fg.assertMethods(t, "sessions.patch")
		close(release)

		kinds := awaitTaskEvents(t, store, binding, typesv2.MessageAgentTaskCompleted, typesv2.MessageAgentTaskFailed)
		if countKind(kinds, typesv2.MessageAgentTaskCompleted) != 1 {
			t.Fatalf("task events = %v, want completed", kinds)
		}
		fg.assertMethods(t, "sessions.patch", "sessions.patch", "sessions.send")
		assertPatch(t, fg.recorded()[1], "session-1", "")
	})

	t.Run("no pending switch", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		fg := newFakeGateway(t)
		gs := fg.dial(t, "session-1")
		store, binding := startControlTask(t, gs, "task-immediate")
		kinds := awaitTaskEvents(t, store, binding, typesv2.MessageAgentTaskCompleted, typesv2.MessageAgentTaskFailed)
		if countKind(kinds, typesv2.MessageAgentTaskCompleted) != 1 {
			t.Fatalf("task events = %v, want completed", kinds)
		}
		fg.assertMethods(t, "sessions.send")
	})
}
