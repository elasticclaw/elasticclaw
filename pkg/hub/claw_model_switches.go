package hub

import (
	"encoding/json"
	"time"

	"github.com/elasticclaw/elasticclaw/pkg/types"
)

// clawModelSwitchLimit bounds types.Claw.ModelSwitches: the claw card shows a
// short recent timeline, not the whole run history.
const clawModelSwitchLimit = 5

// clawModelSwitches returns the newest model_selected events of the claw's
// task run, newest first. Statuses that are not user-visible changes
// (unchanged, superseded, resent) are skipped. Claws without a task run, and
// read errors, yield nil: the card simply shows no timeline.
func (s *Server) clawModelSwitches(clawID string) []types.ClawModelSwitch {
	rows, err := s.db.Query(`
		SELECT e.event_time, e.detail
		  FROM task_run_events e
		  JOIN claws c ON c.task_run_id = e.run_id
		 WHERE c.id = ? AND e.event_type = ?
		   AND json_extract(e.detail, '$.status') IN (?, ?, ?, ?, ?)
		 ORDER BY e.event_time DESC, e.id DESC
		 LIMIT ?`,
		clawID, taskRunEventModelSelected,
		stageModelStatusApplied, stageModelStatusReapplied, stageModelStatusFallback,
		stageModelStatusPending, stageModelStatusDeferred, clawModelSwitchLimit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []types.ClawModelSwitch
	for rows.Next() {
		var eventTime int64
		var raw string
		if err := rows.Scan(&eventTime, &raw); err != nil {
			return out
		}
		var d struct {
			StageID        string `json:"stage_id"`
			Requested      string `json:"requested_model"`
			Previous       string `json:"previous_model"`
			Status         string `json:"status"`
			FallbackReason string `json:"fallback_reason"`
		}
		if json.Unmarshal([]byte(raw), &d) != nil {
			continue
		}
		out = append(out, types.ClawModelSwitch{
			At:             time.UnixMilli(eventTime).UTC(),
			StageID:        d.StageID,
			Previous:       d.Previous,
			Requested:      d.Requested,
			Status:         d.Status,
			FallbackReason: d.FallbackReason,
		})
	}
	return out
}
