package pipeline_test

import (
	"strings"
	"testing"

	"github.com/elasticclaw/elasticclaw/pkg/hub/pipeline"
)

const sampleYAML = `
stages:
  - id: working
    label: "Working"
    entry: true
    on_enter:
      inject: |
        Read your BOOTSTRAP.md and start working on the issue.

  - id: pr_opened
    label: "PR Opened"
    triggers:
      - message_contains: "[DONE]"
    on_enter:
      move_issue: "In Review"
      inject: |
        PR created. Watch for CI results and review comments.

  - id: merged
    label: "Merged"
    triggers:
      - pr_merged:
    terminal: true

  - id: closed_no_merge
    label: "Closed Without Merge"
    triggers:
      - pr_closed:
    on_enter:
      inject: |
        PR was closed without merging. Decide: reopen, new PR, or ask the user.
`

func TestParse(t *testing.T) {
	p, err := pipeline.Parse([]byte(sampleYAML))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(p.Stages) != 4 {
		t.Fatalf("expected 4 stages, got %d", len(p.Stages))
	}
}

func TestParseStageIssueLabelSkips(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels:
          - no review loop
      go_to: detect_android_changes
    skip_unless:
      issue_labels:
        labels:
          - with review loop
      go_to: detect_android_changes
  - id: detect_android_changes
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	stage := p.Stages[0]
	if stage.SkipIf == nil || stage.SkipIf.IssueLabels == nil {
		t.Fatalf("expected skip_if issue_labels to parse: %#v", stage.SkipIf)
	}
	if got := stage.SkipIf.IssueLabels.Labels; len(got) != 1 || got[0] != "no review loop" {
		t.Fatalf("skip_if labels = %#v, want [no review loop]", got)
	}
	if stage.SkipIf.GoTo != "detect_android_changes" {
		t.Fatalf("skip_if go_to = %q, want detect_android_changes", stage.SkipIf.GoTo)
	}
	if stage.SkipUnless == nil || stage.SkipUnless.IssueLabels == nil {
		t.Fatalf("expected skip_unless issue_labels to parse: %#v", stage.SkipUnless)
	}
	if got := stage.SkipUnless.IssueLabels.Labels; len(got) != 1 || got[0] != "with review loop" {
		t.Fatalf("skip_unless labels = %#v, want [with review loop]", got)
	}
	if stage.SkipUnless.GoTo != "detect_android_changes" {
		t.Fatalf("skip_unless go_to = %q, want detect_android_changes", stage.SkipUnless.GoTo)
	}
}

func TestParseRejectsInvalidStageIssueLabelSkips(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "go_to missing",
			yaml: `
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels: [no review loop]
`,
			want: "go_to",
		},
		{
			name: "unknown go_to",
			yaml: `
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels: [no review loop]
      go_to: missing
`,
			want: "missing",
		},
		{
			name: "self go_to",
			yaml: `
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels: [no review loop]
      go_to: review_loop
`,
			want: "itself",
		},
		{
			name: "skip cycle",
			yaml: `
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels: [no review loop]
      go_to: detect_android_changes
  - id: detect_android_changes
    skip_unless:
      issue_labels:
        labels: [with android changes]
      go_to: review_loop
`,
			want: "cycle",
		},
		{
			name: "empty labels",
			yaml: `
stages:
  - id: review_loop
    skip_if:
      issue_labels:
        labels: []
      go_to: detect_android_changes
  - id: detect_android_changes
`,
			want: "labels",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := pipeline.Parse([]byte(tt.yaml))
			if err == nil {
				t.Fatalf("Parse succeeded, want error containing %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Parse error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestParseMoveIssueObject(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: working
    entry: true
    on_enter:
      move_issue:
        status: "Agent Needs Review"
        issue_id: "{{.Inputs.issue_id}}"
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	stage := p.EntryStage()
	if stage == nil {
		t.Fatal("expected entry stage")
	}
	if stage.OnEnter.MoveIssue.Status != "Agent Needs Review" {
		t.Fatalf("status = %q, want Agent Needs Review", stage.OnEnter.MoveIssue.Status)
	}
	if stage.OnEnter.MoveIssue.IssueID != "{{.Inputs.issue_id}}" {
		t.Fatalf("issue_id = %q, want template", stage.OnEnter.MoveIssue.IssueID)
	}
}

func TestParseCommentIssueScalar(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: notify
    entry: true
    on_enter:
      comment_issue: "hello"
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	action := p.Stages[0].OnEnter.CommentIssue
	if action.Body != "hello" {
		t.Fatalf("body = %q, want hello", action.Body)
	}
	if action.IssueID != "" {
		t.Fatalf("issue_id = %q, want empty", action.IssueID)
	}
}

func TestParseCommentIssueMapping(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: notify
    entry: true
    on_enter:
      comment_issue:
        body: "Ticket: {{.Issue.Identifier}}"
        issue_id: "{{.Inputs.issue_id}}"
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	action := p.Stages[0].OnEnter.CommentIssue
	if action.Body != "Ticket: {{.Issue.Identifier}}" {
		t.Fatalf("body = %q", action.Body)
	}
	if action.IssueID != "{{.Inputs.issue_id}}" {
		t.Fatalf("issue_id = %q", action.IssueID)
	}
}

func TestParseCommentIssueAbsent(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: notify
    entry: true
    on_enter:
      inject: hello
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	action := p.Stages[0].OnEnter.CommentIssue
	if action != (pipeline.CommentIssueAction{}) {
		t.Fatalf("expected zero-value CommentIssueAction, got %#v", action)
	}
}

func TestParseCommentIssueEmptyStringRejected(t *testing.T) {
	_, err := pipeline.Parse([]byte(`
stages:
  - id: notify
    entry: true
    on_enter:
      comment_issue: ""
`))
	if err == nil {
		t.Fatal("expected parse error for empty comment_issue string")
	}
	if !strings.Contains(err.Error(), "body must be a non-empty string") {
		t.Fatalf("error = %v, want mention of body must be a non-empty string", err)
	}
}

func TestParseCommentIssueEmptyMappingRejected(t *testing.T) {
	_, err := pipeline.Parse([]byte(`
stages:
  - id: notify
    entry: true
    on_enter:
      comment_issue: {}
`))
	if err == nil {
		t.Fatal("expected parse error for empty comment_issue mapping")
	}
	if !strings.Contains(err.Error(), "body must be a non-empty string") {
		t.Fatalf("error = %v, want mention of body must be a non-empty string", err)
	}
}

func TestParseRunAction(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: pre_commit
    on_enter:
      run:
        command: clawpatch ci --format json --output .elasticclaw/clawpatch/report.json
        continue_on_error: true
        timeout: 15m
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(p.Stages) != 1 {
		t.Fatalf("expected 1 stage, got %d", len(p.Stages))
	}
	run := p.Stages[0].OnEnter.Run
	if run.Command != "clawpatch ci --format json --output .elasticclaw/clawpatch/report.json" {
		t.Fatalf("command = %q", run.Command)
	}
	if !run.ContinueOnError {
		t.Fatal("expected continue_on_error")
	}
	if run.Timeout != "15m" {
		t.Fatalf("timeout = %q, want 15m", run.Timeout)
	}
}

func TestParseDependencyUpdatesAction(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: deps
    on_enter:
      dependency_updates:
        ecosystems: [go, npm]
        paths: ["."]
        exclude_paths: [dagger]
        grouping: all
        include_major: false
        output: deps
        timeout: 20m
        continue_on_error: true
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	action := p.Stages[0].OnEnter.DependencyUpdates
	if !action.Enabled {
		t.Fatal("dependency_updates should be marked enabled when present")
	}
	if action.Output != "deps" {
		t.Fatalf("output = %q, want deps", action.Output)
	}
	if action.Timeout != "20m" {
		t.Fatalf("timeout = %q, want 20m", action.Timeout)
	}
	if !action.ContinueOnError {
		t.Fatal("expected continue_on_error")
	}
	if strings.Join(action.ExcludePaths, ",") != "dagger" {
		t.Fatalf("exclude_paths = %v, want [dagger]", action.ExcludePaths)
	}
}

func TestParseEmptyDependencyUpdatesAction(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: deps
    on_enter:
      dependency_updates: {}
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if !p.Stages[0].OnEnter.DependencyUpdates.Enabled {
		t.Fatal("empty dependency_updates block should still enable the action")
	}
}

func TestEntryStage(t *testing.T) {
	p, _ := pipeline.Parse([]byte(sampleYAML))
	entry := p.EntryStage()
	if entry == nil {
		t.Fatal("expected entry stage, got nil")
	}
	if entry.ID != "working" {
		t.Errorf("expected entry stage id 'working', got %q", entry.ID)
	}
}

func TestStageForMessageContains(t *testing.T) {
	p, _ := pipeline.Parse([]byte(sampleYAML))
	s := p.StageForMessageContains("[DONE] https://github.com/org/repo/pull/1")
	if s == nil {
		t.Fatal("expected to match message_contains trigger")
	}
	if s.ID != "pr_opened" {
		t.Errorf("expected 'pr_opened', got %q", s.ID)
	}
}

// TestStageForMessageContainsAnchoring pins the line-start anchoring that
// NEXT-724 and NEXT-707 paid for. The "does not match" cases are the verbatim
// text from those two incidents; the "matches" cases are decorated forms this
// hub has actually seen agents send. A regression on either side is expensive:
// a spurious match burns a run, a missed match freezes the pipeline forever.
func TestStageForMessageContainsAnchoring(t *testing.T) {
	// Mirrors the real workflow tokens so the incident messages below can be
	// quoted verbatim, token included.
	const signalYAML = `
stages:
  - id: working
    label: "Working"
    entry: true

  - id: review_loop
    label: "Review Loop"
    triggers:
      - message_contains: "[IMPLEMENTATION_DONE]"

  # Every token the decoration cases below use MUST have a trigger here. Without
  # this stage, a "**[REVIEW_LOOP_PASSED]**" case matched nothing and was
  # satisfied by an unrelated "[DONE]" line further down the same message — the
  # decoration set had no real coverage at all and mutating it stayed green.
  - id: android_validation
    label: "Android Validation"
    triggers:
      - message_contains: "[REVIEW_LOOP_PASSED]"

  - id: pr_opened
    label: "PR Opened"
    triggers:
      - message_contains: "[DONE]"
`
	p, err := pipeline.Parse([]byte(signalYAML))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	tests := []struct {
		name    string
		message string
		want    string // stage ID, empty means no transition
	}{
		{
			name:    "bare token opening the message",
			message: "[DONE] https://github.com/org/repo/pull/1",
			want:    "pr_opened",
		},
		// Every character of signalDecoration is pinned by at least one case:
		// removing it from the set makes this test fail. The mapping is not
		// one-to-one — dropping ' ' fails both the indented and the heading case
		// (the heading needs the space after the hashes), and dropping '`' fails
		// both backticked cases.
		{
			// pins '*'
			name:    "bold token",
			message: "**[REVIEW_LOOP_PASSED]**",
			want:    "android_validation",
		},
		{
			// pins '_'
			name:    "italic token",
			message: "_[REVIEW_LOOP_PASSED]_",
			want:    "android_validation",
		},
		{
			// pins '#'
			name:    "token as a heading",
			message: "### [REVIEW_LOOP_PASSED]\n\nAll lenses converged.",
			want:    "android_validation",
		},
		{
			// pins '`'
			name:    "backticked token",
			message: "`[DONE]` https://github.com/org/repo/pull/1",
			want:    "pr_opened",
		},
		{
			// The suffixed form REVIEW_LOOP.md documents. The suffix must not
			// change gating — it exists so downstream cannot mistake a degraded
			// pass for a clean one.
			name:    "token with documented suffix",
			message: "[REVIEW_LOOP_PASSED] degraded=security",
			want:    "android_validation",
		},
		{
			name:    "token with unresolved suffix, backticked",
			message: "`[REVIEW_LOOP_PASSED]` unresolved=3\n\nThree findings carried forward.",
			want:    "android_validation",
		},
		{
			name:    "token opening a later line",
			message: "Implementation is committed locally and the tests pass.\n\n[IMPLEMENTATION_DONE]",
			want:    "review_loop",
		},
		{
			// pins ' '
			name:    "space-indented token",
			message: "  [DONE] https://github.com/org/repo/pull/1",
			want:    "pr_opened",
		},
		{
			// pins '\t'
			name:    "tab-indented token",
			message: "Summary of the run:\n\n\t[DONE] https://github.com/org/repo/pull/1",
			want:    "pr_opened",
		},
		{
			name:    "lowercase token",
			message: "[done] https://github.com/org/repo/pull/1",
			want:    "pr_opened",
		},
		{
			// NEXT-724, verbatim: the claw had no ticket and was listing the
			// process it would follow once it got one. Substring matching read
			// this as the signal itself and jumped to review_loop.
			name:    "NEXT-724 numbered list describing the future process",
			message: "5. Commit locally and signal `[IMPLEMENTATION_DONE]` per the lifecycle table.",
			want:    "",
		},
		{
			// NEXT-707, verbatim: the agent explained why it was NOT signalling,
			// and was declared finished for saying so.
			name:    "NEXT-707 refusal to signal",
			message: "No implementation exists yet, so there is nothing to commit/push/PR —\nsending `[DONE]` now would be a false signal.",
			want:    "",
		},
		{
			name:    "token quoted mid-sentence",
			message: "The workflow ends when I reply with [DONE] and the PR URLs.",
			want:    "",
		},
		{
			name:    "token inside a blockquoted instruction",
			message: "> Then reply with `[DONE]` on the first line.",
			want:    "",
		},
		{
			// Decoration is allowed BEFORE the token, never prose. Bolding a
			// whole sentence must not smuggle a mid-sentence token in.
			name:    "bolded sentence containing the token",
			message: "**I am not sending [REVIEW_LOOP_PASSED] until the security lens returns.**",
			want:    "",
		},
		{
			name:    "token in a heading sentence",
			message: "### Why [REVIEW_LOOP_PASSED] is premature",
			want:    "",
		},
		{
			name:    "empty message",
			message: "",
			want:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ""
			if stage := p.StageForMessageContains(tt.message); stage != nil {
				got = stage.ID
			}
			if got != tt.want {
				t.Errorf("StageForMessageContains(%q) = %q, want %q", tt.message, got, tt.want)
			}
		})
	}
}

// TestMessageMentionsUnanchored pins the predicate the hub's nudge is built on.
// It must be exactly the complement of MessageSignals within "the token appears
// at all": if these two ever both return false for a message containing the
// token, the run freezes with nobody told, which is the failure anchoring
// introduces and the nudge exists to undo.
func TestMessageMentionsUnanchored(t *testing.T) {
	tests := []struct {
		name           string
		message        string
		token          string
		wantSignals    bool
		wantUnanchored bool
	}{
		{
			name:           "anchored signal is not a stray mention",
			message:        "[DONE] https://github.com/org/repo/pull/1",
			token:          "[DONE]",
			wantSignals:    true,
			wantUnanchored: false,
		},
		{
			// The dominant risk case: an inject that only said "say [DONE]" and
			// an agent that obliged mid-sentence.
			name:           "mid-sentence token is a stray mention",
			message:        "Implementation complete, so [READY_TO_COMMIT].",
			token:          "[READY_TO_COMMIT]",
			wantSignals:    false,
			wantUnanchored: true,
		},
		{
			// Anchored once and quoted again: the agent signalled correctly, so
			// nudging would be noise.
			name:           "anchored plus a later stray mention",
			message:        "[DONE] https://x/pull/1\n\nI sent [DONE] as instructed.",
			token:          "[DONE]",
			wantSignals:    true,
			wantUnanchored: false,
		},
		{
			name:           "token absent entirely",
			message:        "Still working on the migration.",
			token:          "[DONE]",
			wantSignals:    false,
			wantUnanchored: false,
		},
		{
			name:           "case-insensitive stray mention",
			message:        "I will not say [terminate] yet.",
			token:          "[TERMINATE]",
			wantSignals:    false,
			wantUnanchored: true,
		},
		{
			name:           "empty token never matches either way",
			message:        "anything",
			token:          "",
			wantSignals:    false,
			wantUnanchored: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pipeline.MessageSignals(tt.message, tt.token); got != tt.wantSignals {
				t.Errorf("MessageSignals(%q, %q) = %v, want %v", tt.message, tt.token, got, tt.wantSignals)
			}
			if got := pipeline.MessageMentionsUnanchored(tt.message, tt.token); got != tt.wantUnanchored {
				t.Errorf("MessageMentionsUnanchored(%q, %q) = %v, want %v", tt.message, tt.token, got, tt.wantUnanchored)
			}
		})
	}
}

func TestMessageContainsTokens(t *testing.T) {
	const yamlSrc = `
stages:
  - id: a
    entry: true
    triggers:
      - message_contains: "[IMPLEMENTATION_DONE]"
  - id: b
    triggers:
      - message_contains: "[DONE]"
      - pr_merged: {}
  - id: c
    triggers:
      - message_contains: "[DONE]"
  - id: d
    triggers:
      - pr_closed: {}
`
	p, err := pipeline.Parse([]byte(yamlSrc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := p.MessageContainsTokens()
	want := []string{"[IMPLEMENTATION_DONE]", "[DONE]"}
	if len(got) != len(want) {
		t.Fatalf("MessageContainsTokens() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("MessageContainsTokens() = %v, want %v", got, want)
		}
	}
}

func TestStageForPRMerged(t *testing.T) {
	p, _ := pipeline.Parse([]byte(sampleYAML))
	s := p.StageForPRMerged()
	if s == nil {
		t.Fatal("expected pr_merged stage")
	}
	if s.ID != "merged" {
		t.Errorf("expected 'merged', got %q", s.ID)
	}
}

func TestStageForPRClosed(t *testing.T) {
	p, _ := pipeline.Parse([]byte(sampleYAML))
	s := p.StageForPRClosed()
	if s == nil {
		t.Fatal("expected pr_closed stage")
	}
	if s.ID != "closed_no_merge" {
		t.Errorf("expected 'closed_no_merge', got %q", s.ID)
	}
}

func TestParseEmpty(t *testing.T) {
	_, err := pipeline.Parse([]byte(""))
	if err != nil {
		t.Fatalf("unexpected error parsing empty yaml: %v", err)
	}
}

func TestParseInvalid(t *testing.T) {
	// A tab character at the start of a line is a YAML parse error
	_, err := pipeline.Parse([]byte("stages:\n\t- id: bad"))
	if err == nil {
		t.Fatal("expected parse error for invalid yaml")
	}
}

func TestParseJudgeAction(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: review
    label: "Review"
    on_enter:
      judge:
        model: anthropic/claude-sonnet-4-6
        inputs:
          - issue
          - git_diff
          - test_output
        require:
          verdict: pass
        instructions: |
          Review the diff for correctness, security, regressions, and missing tests.
          Return pass/fail with specific required fixes.
        output: review_result
        continue_on_error: false
        max_tokens: 4096
        timeout: 2m
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(p.Stages) != 1 {
		t.Fatalf("expected 1 stage, got %d", len(p.Stages))
	}
	judge := p.Stages[0].OnEnter.Judge
	if judge.Instructions == "" {
		t.Fatal("expected judge instructions")
	}
	if judge.Model != "anthropic/claude-sonnet-4-6" {
		t.Fatalf("model = %q, want anthropic/claude-sonnet-4-6", judge.Model)
	}
	if len(judge.Inputs) != 3 {
		t.Fatalf("expected 3 inputs, got %d", len(judge.Inputs))
	}
	if judge.Inputs[0] != pipeline.JudgeInputIssue {
		t.Fatalf("input[0] = %q, want issue", judge.Inputs[0])
	}
	if judge.Inputs[1] != pipeline.JudgeInputGitDiff {
		t.Fatalf("input[1] = %q, want git_diff", judge.Inputs[1])
	}
	if judge.Inputs[2] != pipeline.JudgeInputTestOutput {
		t.Fatalf("input[2] = %q, want test_output", judge.Inputs[2])
	}
	if judge.Require.Verdict != "pass" {
		t.Fatalf("require.verdict = %q, want pass", judge.Require.Verdict)
	}
	if judge.Output != "review_result" {
		t.Fatalf("output = %q, want review_result", judge.Output)
	}
	if judge.ContinueOnError {
		t.Fatal("expected continue_on_error=false")
	}
	if judge.MaxTokens != 4096 {
		t.Fatalf("max_tokens = %d, want 4096", judge.MaxTokens)
	}
	if judge.Timeout != "2m" {
		t.Fatalf("timeout = %q, want 2m", judge.Timeout)
	}
}

func TestParseJudgeActionMinimal(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: review
    on_enter:
      judge:
        inputs:
          - issue
        instructions: "Review this"
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	judge := p.Stages[0].OnEnter.Judge
	if judge.Instructions != "Review this" {
		t.Fatalf("instructions = %q", judge.Instructions)
	}
	if judge.Model != "" {
		t.Fatalf("expected empty model, got %q", judge.Model)
	}
	if judge.Require.Verdict != "" {
		t.Fatalf("expected empty require.verdict, got %q", judge.Require.Verdict)
	}
}

func TestJudgeInputConstants(t *testing.T) {
	if pipeline.JudgeInputIssue != "issue" {
		t.Fatalf("JudgeInputIssue = %q", pipeline.JudgeInputIssue)
	}
	if pipeline.JudgeInputGitDiff != "git_diff" {
		t.Fatalf("JudgeInputGitDiff = %q", pipeline.JudgeInputGitDiff)
	}
	if pipeline.JudgeInputTestOutput != "test_output" {
		t.Fatalf("JudgeInputTestOutput = %q", pipeline.JudgeInputTestOutput)
	}
	if pipeline.JudgeInputFiles != "files" {
		t.Fatalf("JudgeInputFiles = %q", pipeline.JudgeInputFiles)
	}
}

func TestStageForJudgeVerdictPass(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: review
    on_enter:
      judge:
        instructions: "Review"
        inputs: [issue]
  - id: pr
    triggers:
      - judge_verdict: pass
    on_enter:
      inject: "Create PR"
  - id: fix
    triggers:
      - judge_verdict: fail
    on_enter:
      inject: "Fix issues"
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	passStage := p.StageForJudgeVerdict("pass")
	if passStage == nil {
		t.Fatal("expected stage for pass verdict")
	}
	if passStage.ID != "pr" {
		t.Fatalf("pass stage id = %q, want pr", passStage.ID)
	}
	failStage := p.StageForJudgeVerdict("fail")
	if failStage == nil {
		t.Fatal("expected stage for fail verdict")
	}
	if failStage.ID != "fix" {
		t.Fatalf("fail stage id = %q, want fix", failStage.ID)
	}
}

func TestStageForJudgeVerdictNoMatch(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: review
    on_enter:
      judge:
        instructions: "Review"
        inputs: [issue]
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if p.StageForJudgeVerdict("pass") != nil {
		t.Fatal("expected nil for no match")
	}
}

func TestStageForJudgeVerdictCaseInsensitive(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: pr
    triggers:
      - judge_verdict: PASS
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	stage := p.StageForJudgeVerdict("pass")
	if stage == nil {
		t.Fatal("expected case-insensitive match")
	}
}

func TestHasPlanGateRequiresPlanGateFlagAndGate(t *testing.T) {
	// Ordinary validation gate must NOT opt out of freeform plan approval.
	validationOnly, err := pipeline.Parse([]byte(`
stages:
  - id: validation
    gate:
      output: validation
      pass:
        path: status
        values: [clean]
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if validationOnly.HasPlanGate() {
		t.Fatal("validation gate without plan_gate should not count as plan gate")
	}

	// plan_gate without gate block is incomplete.
	flagOnly, err := pipeline.Parse([]byte(`
stages:
  - id: plan
    plan_gate: true
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if flagOnly.HasPlanGate() {
		t.Fatal("plan_gate without gate block should not count")
	}

	// Full deterministic plan gate.
	plan, err := pipeline.Parse([]byte(`
stages:
  - id: plan_validate
    plan_gate: true
    gate:
      output: plan
      pass:
        path: status
        values: [ok]
      fail:
        path: status
        values: [incomplete]
      required: true
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if !plan.HasPlanGate() {
		t.Fatal("expected HasPlanGate true for plan_gate + gate")
	}
	if !plan.Stages[0].PlanGate {
		t.Fatal("expected PlanGate flag parsed")
	}
}

func TestParseGateAction(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: android_validation
    label: "Android Validation"
    on_enter:
      run:
        command: python3 scripts/run_android_codebuild.py --source-dir next_mobile
        output: android_validation
    gate:
      output: android_validation
      pass:
        path: status
        values:
          - passed
          - skipped
      fail:
        path: status
        values:
          - failed
          - error
      required: true
      treat_skipped_as_pass: true
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(p.Stages) != 1 {
		t.Fatalf("expected 1 stage, got %d", len(p.Stages))
	}
	stage := p.Stages[0]
	if stage.Gate == nil {
		t.Fatal("expected gate")
	}
	if stage.Gate.Output != "android_validation" {
		t.Fatalf("gate.output = %q, want android_validation", stage.Gate.Output)
	}
	if stage.Gate.Pass.Path != "status" {
		t.Fatalf("gate.pass.path = %q, want status", stage.Gate.Pass.Path)
	}
	if len(stage.Gate.Pass.Values) != 2 {
		t.Fatalf("expected 2 pass values, got %d", len(stage.Gate.Pass.Values))
	}
	if stage.Gate.Pass.Values[0] != "passed" {
		t.Fatalf("gate.pass.values[0] = %q", stage.Gate.Pass.Values[0])
	}
	if stage.Gate.Fail.Path != "status" {
		t.Fatalf("gate.fail.path = %q, want status", stage.Gate.Fail.Path)
	}
	if len(stage.Gate.Fail.Values) != 2 {
		t.Fatalf("expected 2 fail values, got %d", len(stage.Gate.Fail.Values))
	}
	if !stage.Gate.Required {
		t.Fatal("expected gate.required=true")
	}
	if !stage.Gate.TreatSkippedAsPass {
		t.Fatal("expected gate.treat_skipped_as_pass=true")
	}
}

func TestParseGateResultTrigger(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: create_pr
    triggers:
      - gate_result:
          stage: android_validation
          verdict: pass
  - id: fix_android
    triggers:
      - gate_result:
          stage: android_validation
          verdict: fail
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(p.Stages) != 2 {
		t.Fatalf("expected 2 stages, got %d", len(p.Stages))
	}
	passStage := p.StageForGateResult("android_validation", "pass")
	if passStage == nil {
		t.Fatal("expected stage for gate_result pass")
	}
	if passStage.ID != "create_pr" {
		t.Fatalf("pass stage id = %q, want create_pr", passStage.ID)
	}
	failStage := p.StageForGateResult("android_validation", "fail")
	if failStage == nil {
		t.Fatal("expected stage for gate_result fail")
	}
	if failStage.ID != "fix_android" {
		t.Fatalf("fail stage id = %q, want fix_android", failStage.ID)
	}
}

func TestStageForGateResultCaseInsensitive(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: pr
    triggers:
      - gate_result:
          stage: android_validation
          verdict: PASS
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	stage := p.StageForGateResult("android_validation", "pass")
	if stage == nil {
		t.Fatal("expected case-insensitive match")
	}
}

func TestParseOutputMatchesTrigger(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: create_pr
    triggers:
      - output_matches:
          output: android_validation
          path: status
          any_of:
            - passed
            - skipped
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if len(p.Stages) != 1 {
		t.Fatalf("expected 1 stage, got %d", len(p.Stages))
	}
	triggers := p.Stages[0].Triggers
	if len(triggers) != 1 {
		t.Fatalf("expected 1 trigger, got %d", len(triggers))
	}
	om := triggers[0].OutputMatches
	if om == nil {
		t.Fatal("expected output_matches trigger")
	}
	if om.Output != "android_validation" {
		t.Fatalf("output = %q, want android_validation", om.Output)
	}
	if om.Path != "status" {
		t.Fatalf("path = %q, want status", om.Path)
	}
	if len(om.AnyOf) != 2 {
		t.Fatalf("expected 2 any_of values, got %d", len(om.AnyOf))
	}
	if om.AnyOf[0] != "passed" {
		t.Fatalf("any_of[0] = %q", om.AnyOf[0])
	}
}

func TestStageForOutputMatches(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: create_pr
    triggers:
      - output_matches:
          output: build_info
          path: status
          any_of:
            - success
            - skipped
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	outputs := map[string]map[string]interface{}{
		"build_info": {"status": "success"},
	}
	stage := p.StageForOutputMatches(outputs)
	if stage == nil {
		t.Fatal("expected stage for output_matches")
	}
	if stage.ID != "create_pr" {
		t.Fatalf("stage id = %q, want create_pr", stage.ID)
	}
	// No match case
	outputs2 := map[string]map[string]interface{}{
		"build_info": {"status": "failed"},
	}
	if p.StageForOutputMatches(outputs2) != nil {
		t.Fatal("expected nil for no match")
	}
}

func TestGetJSONPath(t *testing.T) {
	m := map[string]interface{}{
		"status": "passed",
		"details": map[string]interface{}{
			"duration": "45s",
			"nested": map[string]interface{}{
				"value": 42,
			},
		},
	}
	if v := pipeline.GetJSONPath(m, "status"); v != "passed" {
		t.Fatalf("status = %v, want passed", v)
	}
	if v := pipeline.GetJSONPath(m, "details.duration"); v != "45s" {
		t.Fatalf("details.duration = %v, want 45s", v)
	}
	if v := pipeline.GetJSONPath(m, "details.nested.value"); v != 42 {
		t.Fatalf("details.nested.value = %v, want 42", v)
	}
	if v := pipeline.GetJSONPath(m, "missing"); v != nil {
		t.Fatalf("missing = %v, want nil", v)
	}
	if v := pipeline.GetJSONPath(m, "details.missing"); v != nil {
		t.Fatalf("details.missing = %v, want nil", v)
	}
}

func TestParseNotifyAction(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: announce
    on_enter:
      notify:
        via: eng-agents
        text: "PR merged: {{.Issue.URL}}"
        subject: "{{.Issue.Identifier}} merged"
        severity: warning
        target: "{{.Outputs.build.channel}}"
        options:
          unfurl_links: false
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	action := p.Stages[0].OnEnter.Notify
	if !action.Enabled {
		t.Fatal("notify block should be marked enabled when present")
	}
	if action.Via != "eng-agents" {
		t.Fatalf("via = %q, want eng-agents", action.Via)
	}
	if action.Text != "PR merged: {{.Issue.URL}}" {
		t.Fatalf("text = %q", action.Text)
	}
	if action.Subject != "{{.Issue.Identifier}} merged" {
		t.Fatalf("subject = %q", action.Subject)
	}
	if action.Severity != "warning" {
		t.Fatalf("severity = %q, want warning", action.Severity)
	}
	if action.Target != "{{.Outputs.build.channel}}" {
		t.Fatalf("target = %q", action.Target)
	}
	if v, ok := action.Options["unfurl_links"].(bool); !ok || v {
		t.Fatalf("options.unfurl_links = %#v, want false", action.Options["unfurl_links"])
	}
}

func TestParseNotifyActionBadSeverityIsNotFatal(t *testing.T) {
	// A severity typo is rejected when the workflow is SAVED
	// (TestWorkflowPushRejectsInvalidNotifySeverity in pkg/hub). Parse must
	// stay lenient: failing here would make one notify typo stop every stage
	// action of an already-running pipeline, not just the notification.
	p, err := pipeline.Parse([]byte(`
stages:
  - id: announce
    on_enter:
      notify:
        via: eng-agents
        text: hello
        severity: urgent
`))
	if err != nil {
		t.Fatalf("Parse error = %v, want the pipeline to survive a notify typo", err)
	}
	if got := p.Stages[0].OnEnter.Notify.Severity; got != "urgent" {
		t.Fatalf("severity = %q, want the raw value preserved for the validator", got)
	}
}

func TestParseNotifyActionAbsent(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: working
    on_enter:
      inject: hello
`))
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	if p.Stages[0].OnEnter.Notify.Enabled {
		t.Fatal("absent notify block must not be enabled")
	}
}

// A notify block without a usable "via" must NOT be a parse error: every
// caller treats a Parse failure as "no pipeline", so a fatal error here would
// silently disable stage transitions, gates and PR handling for the whole
// workflow over a notification typo. The action stays enabled with a blank
// Via so the runner can warn loudly on every attempted send (and the doctor
// flags it before it runs).
func TestParseNotifyActionMissingViaIsNotFatal(t *testing.T) {
	for name, src := range map[string]string{
		"missing": `
stages:
  - id: announce
    on_enter:
      notify:
        text: hello
`,
		"blank": `
stages:
  - id: announce
    on_enter:
      notify:
        via: "   "
        text: hello
`,
	} {
		p, err := pipeline.Parse([]byte(src))
		if err != nil {
			t.Fatalf("%s via: Parse error = %v, want the pipeline to survive a notify typo", name, err)
		}
		action := p.Stages[0].OnEnter.Notify
		if !action.Enabled {
			t.Fatalf("%s via: notify action was dropped, want it enabled so the runtime warns", name)
		}
		if strings.TrimSpace(action.Via) != "" {
			t.Fatalf("%s via: Via = %q, want empty/blank preserved", name, action.Via)
		}
	}
}

func TestInitialPlanEnabled(t *testing.T) {
	for _, tt := range []struct {
		name    string
		setting string
		want    bool
	}{
		{name: "default", want: true},
		{name: "enabled", setting: "initial_plan: true\n", want: true},
		{name: "disabled", setting: "initial_plan: false\n", want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, err := pipeline.Parse([]byte(tt.setting + sampleYAML))
			if err != nil {
				t.Fatal(err)
			}
			if got := p.InitialPlanEnabled(); got != tt.want {
				t.Fatalf("InitialPlanEnabled = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPipelineParseAcceptsStageModel(t *testing.T) {
	p, err := pipeline.Parse([]byte(`
stages:
  - id: plan
    entry: true
    model: anthropic/claude-sonnet-4-6
  - id: quick
    model: haiku
  - id: cli
    model: codex/x
  - id: unset
  - id: done
    terminal: true
    model: openai/gpt-5.5
`))
	if err != nil {
		t.Fatalf("Parse must stay lenient about stage models, got: %v", err)
	}
	want := map[string]string{
		"plan":  "anthropic/claude-sonnet-4-6",
		"quick": "haiku",
		"cli":   "codex/x",
		"unset": "",
		"done":  "openai/gpt-5.5",
	}
	if len(p.Stages) != len(want) {
		t.Fatalf("expected %d stages, got %d", len(want), len(p.Stages))
	}
	for _, stage := range p.Stages {
		if stage.Model != want[stage.ID] {
			t.Fatalf("stage %q Model = %q, want %q", stage.ID, stage.Model, want[stage.ID])
		}
	}

	direct := &pipeline.Pipeline{Stages: []pipeline.Stage{
		{ID: "a", Entry: true, Model: "haiku"},
		{ID: "b", Model: "codex/x"},
		{ID: "c", Terminal: true, Model: "openai/gpt-5.5"},
	}}
	if err := direct.Validate(); err != nil {
		t.Fatalf("Validate must not check stage models, got: %v", err)
	}
}

func TestUsesStageModels(t *testing.T) {
	var nilPipeline *pipeline.Pipeline
	if nilPipeline.UsesStageModels() {
		t.Fatal("nil pipeline uses stage models")
	}
	for _, tc := range []struct {
		name string
		yaml string
		want bool
	}{
		{"no models", "stages:\n  - id: a\n    entry: true\n  - id: done\n    terminal: true\n", false},
		{"blank model", "stages:\n  - id: a\n    entry: true\n    model: \"  \"\n", false},
		{"model only on a terminal stage", "stages:\n  - id: a\n    entry: true\n  - id: done\n    terminal: true\n    model: openai/gpt-5.5\n", false},
		{"one stage model", "stages:\n  - id: a\n    entry: true\n  - id: b\n    model: openai/gpt-5.5\n  - id: done\n    terminal: true\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := pipeline.Parse([]byte(tc.yaml))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if got := p.UsesStageModels(); got != tc.want {
				t.Fatalf("UsesStageModels() = %v, want %v", got, tc.want)
			}
		})
	}
}
