package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"stowaway/internal/repo"
	"stowaway/internal/storage/spread"
)

// healSlice is how long scheduled healing or copying goes on at least before a
// backup that is due interrupts it. It is a variable for tests.
var healSlice = 30 * time.Minute

// StartHeal rebuilds what is missing on the members of a redundant set. verify
// also reads everything and repairs damaged parts.
func (a *App) StartHeal(verify bool) (*Job, error) { return a.startHeal("user", verify) }

func (a *App) startHeal(trigger string, verify bool) (*Job, error) {
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	if len(cfg.Destinations) < 2 {
		return nil, errors.New("there is only one destination, so there is nothing to rebuild from")
	}
	return a.startJob(JobHeal, trigger, func(ctx context.Context, r *running, cfg Config) (err error) {
		defer func() {
			if err != nil { // or the schedule would try again every half minute, and do nothing else
				after := a.now().Add(copyRetry)
				a.updateState(func(s *state) { s.HealAfter = after })
			}
		}()
		r.progress(repo.Progress{Phase: "opening"})
		// Not through openForJob: a member replaced by an empty drive or
		// folder is exactly what healing is for. But only a person can know
		// that a missing folder is one of those, and not an unplugged drive.
		opts := stackOptions{fresh: anyDestination}
		if trigger == "schedule" {
			opts.fresh = noDestination
		}
		dests, err := a.loadSecrets(cfg)
		if err != nil {
			a.logf("%v", err)
		}
		st, err := a.buildStack(ctx, dests, cfg.Redundancy, opts)
		if err != nil {
			return err
		}
		defer st.backend.Close()
		a.retire()
		a.mu.Lock()
		a.down = maps.Clone(st.down)
		a.mu.Unlock()
		if st.spread == nil {
			return errors.New("this backup is not spread over several destinations")
		}
		return a.heal(ctx, r, cfg, st, verify)
	})
}

// heal brings the destinations of st up to date. While this process also runs
// the schedule it makes way for backups that become due, and goes on later.
func (a *App) heal(ctx context.Context, r *running, cfg Config, st *stack, verify bool) error {
	hctx, cancel := a.untilBackup(ctx, cfg, verify)
	defer cancel()
	rep, err := st.spread.Heal(hctx, spread.HealOptions{Verify: verify, Progress: func(done, total int64) {
		r.progress(repo.Progress{Phase: "healing", FilesDone: done, FilesTotal: total})
	}})
	if err != nil && (hctx.Err() == nil || ctx.Err() != nil) {
		return err
	}
	rebuilt := fmt.Sprintf("rebuilt %s (%s)", plural(rep.Repaired, "missing or damaged part", "missing or damaged parts"), size(rep.Bytes))
	if err != nil {
		a.updateState(func(s *state) { s.HealAfter = time.Time{} })
		r.edit(func(j *Job) {
			j.Result = &rep
			j.Summary = sentence(rebuilt+" so far") + " It goes on after the next backup."
		})
		return nil
	}

	var away []string
	for _, m := range rep.Unreachable {
		away = append(away, st.members[m].name)
	}
	if len(rep.Unrecoverable)+len(rep.Failed)+len(away) == 0 {
		a.healed()
	} else {
		wait := 6 * time.Hour
		if len(rep.Unrecoverable) > 0 {
			wait = 24 * time.Hour // the daily cleanup may remove them, if they are not needed
		}
		again := a.now().Add(wait)
		a.updateState(func(s *state) { s.HealAfter = again })
	}
	r.edit(func(j *Job) {
		j.Result = &rep
		j.Summary = fmt.Sprintf("Checked %s and %s.", plural(rep.Objects, "object", "objects"), rebuilt)
		if n := len(rep.Unrecoverable); n > 0 {
			j.State = JobPartial
			j.Summary += fmt.Sprintf(" %s cannot be recovered; run a check to see whether any backup needs them.", plural(int64(n), "object", "objects"))
		}
		if n := len(rep.Failed); n > 0 {
			j.State = JobPartial
			j.Summary += fmt.Sprintf(" %s could not be repaired this time.", plural(int64(n), "object", "objects"))
		}
		if len(away) > 0 {
			j.State = JobPartial
			j.Summary += fmt.Sprintf(" Could not be reached: %s.", strings.Join(away, ", "))
		}
	})
	return nil
}
