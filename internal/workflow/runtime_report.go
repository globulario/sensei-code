package workflow

import (
	"context"

	"github.com/globulario/sensei-code/internal/event"
	"github.com/globulario/sensei-code/internal/runtiming"
)

// reportRunTime records, as a payload-free run.timing record just before a
// run's terminal, where
// the run's wall-clock time went: each role, validation, and the slowest
// validation checks. It is informational only. Nothing reads it as authority,
// and it changes no outcome, receipt or candidate. It is built from the task's
// own recorded events, so a record that cannot be read just means no report.
// run.timing belongs to the ending account (endingAccount), so a run stopped by
// the human or by its deadline still reports; nothing else is widened.
//
// Its purpose is that a slow phase shows up after one run. A face-builder check
// once took 85% of every run for weeks before anyone added the numbers up.
func (e *Engine) reportRunTime(ctx context.Context, taskID string) {
	if e.Store == nil {
		return
	}
	evs, err := e.Store.ReadRecord()
	if err != nil || len(evs) == 0 {
		return
	}
	r := runtiming.Of(evs, taskID)
	var worked bool
	for _, d := range r.Phases {
		worked = worked || d > 0
	}
	if !worked {
		// No role ran and nothing was validated (a refusal at the door, a
		// restoration refused): there is no time to attribute.
		return
	}
	e.emitIn(ctx, event.New(e.SessionID, taskID, event.SourceSystem, event.RunTiming, r.String(), nil))
}
