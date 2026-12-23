package hub

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"slices"
)

type taskRunStage struct {
	TenantID  string
	RunID     string
	Seq       int64
	StageID   string
	Label     string
	EnteredAt int64
	ExitedAt  *int64
	Source    string

	// Session model of the stage, from its model_selected events (02 §12.3);
	// all empty when the window holds none. Model is the hub-stored form
	// ("default" until resolveTaskRunStageDefaultModel runs).
	Model          string
	ModelStatus    string
	FallbackReason string
}

// recordTaskRunStageEnteredTx records a stage entry and closes the preceding
// open stage, if any. Live duplicate transition delivery is intentionally a
// no-op so it does not inflate time spent in a stage.
func recordTaskRunStageEnteredTx(tx *sql.Tx, tenantID, runID, stageID, label string, at int64, source string) error {
	var previousSeq int64
	var previousStageID string
	err := tx.QueryRow(`
		SELECT seq, stage_id
		  FROM task_run_stages
		 WHERE tenant_id = ? AND run_id = ? AND exited_at IS NULL
		 ORDER BY seq DESC
		 LIMIT 1`, tenantID, runID).Scan(&previousSeq, &previousStageID)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("find open task run stage tenant=%q run=%q stage=%q: %w", tenantID, runID, stageID, err)
	}
	if err == nil && previousStageID == stageID && source == "live" {
		return nil
	}

	nextSeq := int64(1)
	if err == nil {
		if _, err := tx.Exec(`
			UPDATE task_run_stages
			   SET exited_at = ?
			 WHERE tenant_id = ? AND run_id = ? AND seq = ?`, at, tenantID, runID, previousSeq); err != nil {
			return fmt.Errorf("close task run stage tenant=%q run=%q stage=%q: %w", tenantID, runID, previousStageID, err)
		}
		nextSeq = previousSeq + 1
	} else {
		var lastSeq int64
		if err := tx.QueryRow(`
			SELECT COALESCE(MAX(seq), 0)
			  FROM task_run_stages
			 WHERE tenant_id = ? AND run_id = ?`, tenantID, runID).Scan(&lastSeq); err != nil {
			return fmt.Errorf("find latest task run stage tenant=%q run=%q stage=%q: %w", tenantID, runID, stageID, err)
		}
		nextSeq = lastSeq + 1
	}

	if _, err := tx.Exec(`
		INSERT INTO task_run_stages(tenant_id, run_id, seq, stage_id, label, entered_at, exited_at, source)
		VALUES(?, ?, ?, ?, ?, ?, NULL, ?)`, tenantID, runID, nextSeq, stageID, label, at, source); err != nil {
		return fmt.Errorf("insert task run stage tenant=%q run=%q stage=%q: %w", tenantID, runID, stageID, err)
	}
	return nil
}

func taskRunStagesForRun(db *sql.DB, tenantID, runID string) ([]taskRunStage, error) {
	stages, err := readTaskRunStages(db, tenantID, runID)
	if err != nil || len(stages) == 0 {
		return stages, err
	}
	if err := applyTaskRunStageModels(db, tenantID, runID, stages); err != nil {
		return nil, err
	}
	return stages, nil
}

func readTaskRunStages(db *sql.DB, tenantID, runID string) ([]taskRunStage, error) {
	rows, err := db.Query(`
		SELECT tenant_id, run_id, seq, stage_id, label, entered_at, exited_at, source
		  FROM task_run_stages
		 WHERE tenant_id = ? AND run_id = ?
		 ORDER BY seq ASC`, tenantID, runID)
	if err != nil {
		return nil, fmt.Errorf("list task run stages tenant=%q run=%q: %w", tenantID, runID, err)
	}
	defer rows.Close()

	var stages []taskRunStage
	for rows.Next() {
		var stage taskRunStage
		if err := rows.Scan(&stage.TenantID, &stage.RunID, &stage.Seq, &stage.StageID, &stage.Label, &stage.EnteredAt, &stage.ExitedAt, &stage.Source); err != nil {
			return nil, fmt.Errorf("scan task run stage tenant=%q run=%q: %w", tenantID, runID, err)
		}
		stages = append(stages, stage)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task run stages tenant=%q run=%q: %w", tenantID, runID, err)
	}
	return stages, nil
}

// applyTaskRunStageModels fills each stage's model fields from the run's
// model_selected events inside the stage window [entered_at, end), where end
// is exited_at, else the next stage's entry, else open (02 §12.3). Events are
// the single source. The stage's own origin-stage events set the model and
// status; a fallback of any origin in the window (a later turn, re-apply or
// register one included) moves the model to the default and marks the stage
// fallback for the rest of the window.
func applyTaskRunStageModels(db *sql.DB, tenantID, runID string, stages []taskRunStage) error {
	// rowid breaks event_time ties in insertion order; event_key holds a
	// random uuid and would not.
	rows, err := db.Query(`
		SELECT event_time, detail
		  FROM task_run_events
		 WHERE tenant_id = ? AND run_id = ? AND event_type = ?
		 ORDER BY event_time ASC, rowid ASC`, tenantID, runID, taskRunEventModelSelected)
	if err != nil {
		return fmt.Errorf("list model_selected events tenant=%q run=%q: %w", tenantID, runID, err)
	}
	defer rows.Close()

	stage := 0
	for rows.Next() {
		var at int64
		var detailJSON string
		if err := rows.Scan(&at, &detailJSON); err != nil {
			return fmt.Errorf("scan model_selected event tenant=%q run=%q: %w", tenantID, runID, err)
		}
		for stage < len(stages) && at >= taskRunStageWindowEnd(stages, stage) {
			stage++
		}
		if stage == len(stages) {
			break
		}
		if at < stages[stage].EnteredAt {
			continue
		}
		var detail struct {
			Origin         string `json:"origin"`
			StageID        string `json:"stage_id"`
			AppliedModel   string `json:"applied_model"`
			Status         string `json:"status"`
			FallbackReason string `json:"fallback_reason"`
		}
		if json.Unmarshal([]byte(detailJSON), &detail) != nil {
			continue
		}
		current := &stages[stage]
		switch {
		case detail.Status == stageModelStatusFallback:
			current.Model = detail.AppliedModel
			current.ModelStatus = stageModelStatusFallback
			current.FallbackReason = detail.FallbackReason
		case detail.Origin == stageModelOriginStage && detail.StageID == current.StageID && current.ModelStatus != stageModelStatusFallback:
			current.Model = detail.AppliedModel
			current.ModelStatus = detail.Status
			current.FallbackReason = detail.FallbackReason
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate model_selected events tenant=%q run=%q: %w", tenantID, runID, err)
	}
	return nil
}

// taskRunStageWindowEnd is the exclusive end of stage i's window.
func taskRunStageWindowEnd(stages []taskRunStage, i int) int64 {
	switch {
	case stages[i].ExitedAt != nil:
		return *stages[i].ExitedAt
	case i+1 < len(stages):
		return stages[i+1].EnteredAt
	default:
		return math.MaxInt64
	}
}

// resolveTaskRunStageDefaultModel replaces the stored "default" of the stage
// views with the model it stands for (02 §12.3): the heartbeat model while
// the claw is connected and its session is on the default (the VM default can
// differ from the hub's, G7), else claws.default_model. Unresolvable stays
// "default".
func (s *Server) resolveTaskRunStageDefaultModel(tenantID, clawID string, stages []taskRunStage) error {
	if clawID == "" || !slices.ContainsFunc(stages, func(stage taskRunStage) bool { return stage.Model == stageModelDefault }) {
		return nil
	}
	var applied, defaultModel string
	err := s.db.QueryRow(`SELECT applied_model, COALESCE(default_model,'') FROM claws WHERE id = ? AND tenant_id = ?`, clawID, tenantID).Scan(&applied, &defaultModel)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read default model of claw %q: %w", clawID, err)
	}
	resolved := defaultModel
	if applied == "" || applied == stageModelDefault {
		s.mu.RLock()
		cc := s.claws[clawID]
		s.mu.RUnlock()
		resolved = clawCurrentModel(cc, applied, defaultModel)
	}
	if resolved == "" {
		return nil
	}
	for i := range stages {
		if stages[i].Model == stageModelDefault {
			stages[i].Model = resolved
		}
	}
	return nil
}

func (s *Server) recordTaskRunStageEntered(clawID, stageID, label string) error {
	var tenantID, runID string
	if err := s.db.QueryRow(`
		SELECT t.tenant_id, t.id
		  FROM claws c JOIN task_runs t ON t.id = c.task_run_id
		 WHERE c.id = ?`, clawID).Scan(&tenantID, &runID); err != nil {
		if err == sql.ErrNoRows {
			// Claws without a task run (claws.task_run_id='') are a documented
			// normal case; there is nothing to record for them.
			return nil
		}
		return fmt.Errorf("resolve task run for claw %q: %w", clawID, err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin task run stage transaction: %w", err)
	}
	defer tx.Rollback()
	if err := recordTaskRunStageEnteredTx(tx, tenantID, runID, stageID, label, now().UnixMilli(), "live"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit task run stage tenant=%q run=%q stage=%q: %w", tenantID, runID, stageID, err)
	}
	return nil
}
