package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"stowaway/internal/repo"
)

// alarm is a backup that changed so much that it may record a disaster, such as
// ransomware or a deleted folder, rather than work. Nothing old is deleted
// until the user has looked at it.
type alarm struct {
	Alarm
	Time   time.Time `json:"time"`             // of the suspicious backup
	Good   time.Time `json:"good"`             // of the last one without the change
	Files  int64     `json:"files"`            // in that one
	Gone   int64     `json:"gone,omitempty"`   // of those
	Change int64     `json:"change,omitempty"` // of those
	Source string    `json:"source,omitempty"` // only the files in this folder are meant
	// Personal: only documents, photos and the like are meant.
	Personal bool   `json:"personal,omitempty"`
	Silent   int64  `json:"silent,omitempty"` // files that changed though nothing wrote to them
	First    string `json:"first,omitempty"`  // of those
	// Lost: the file with this state was damaged, and an alarm in it is forgotten.
	Lost bool `json:"lost,omitempty"`
}

var (
	errAlarm    = errors.New("something looked wrong in a recent backup, so nothing old is deleted until you confirm on the status page that it was intended")
	errVanished = errors.New("backups were deleted by something else than Stowaway, so nothing more is deleted until you confirm on the status page that you have seen it")
)

// mayDelete says whether old backups may be deleted now.
func (s state) mayDelete() error {
	switch {
	case s.Alarm != nil:
		return errAlarm
	case s.Vanished != nil:
		return errVanished
	}
	return nil
}

// suspicious compares a backup with the one before it.
func suspicious(prev, cur *repo.Snapshot) *alarm {
	if prev == nil || cur.Parent == "" {
		return nil
	}
	p, c := prev.Stats, cur.Stats
	raise := func(al alarm) *alarm {
		al.Alarm, al.Time, al.Good = Alarm{Snapshot: cur.ID, Before: prev.ID}, cur.Time, prev.Time
		return &al
	}
	rules := func(list []string) []string { // Strip adds its own at the end
		return slices.Compact(slices.Sorted(slices.Values(list)))
	}
	sameRules := slices.Equal(rules(prev.Excludes), rules(cur.Excludes))
	if sameRules && slices.Equal(prev.Sources, cur.Sources) {
		gone := max(p.Files+c.FilesNew-c.Files, 0)
		if touched := gone + c.FilesChanged; touched*2 > p.Files && (touched >= 50 || c.Files == 0 && p.Files >= 5) {
			return raise(alarm{Files: p.Files, Gone: gone, Change: c.FilesChanged})
		}
		// Among all the files of a computer those that matter most are few, so
		// that losing them all would hardly show.
		gone = max(p.Personal+c.PersonalNew-c.Personal, 0)
		if touched := gone + c.PersonalChanged; touched*4 > p.Personal && touched >= 100 {
			return raise(alarm{Files: p.Personal, Gone: gone, Change: c.PersonalChanged, Personal: true})
		}
	}
	for _, now := range c.Sources {
		i := slices.IndexFunc(p.Sources, func(s repo.SourceStat) bool { return s.Path == now.Path })
		if i < 0 {
			continue
		}
		was := p.Sources[i]
		gone := max(was.Files+now.New-now.Files, 0)
		touched := gone + now.Changed
		if now.Files == 0 && was.Files >= 5 || sameRules && touched*2 > was.Files && touched >= 50 {
			return raise(alarm{Files: was.Files, Gone: gone, Change: now.Changed, Source: now.Path})
		}
	}
	if c.Silent > 0 {
		al := alarm{Silent: c.Silent}
		if len(cur.Silent) > 0 {
			al.First = cur.Silent[0]
		}
		return raise(al)
	}
	return nil
}

func (al *alarm) text() string {
	const until = " No old backup is deleted until you confirm"
	if al.Lost {
		return "What Stowaway remembered about earlier backups on this computer was damaged, so it cannot tell whether something was wrong." + until + " that all is well."
	}
	const day = "2 January 15:04"
	good := al.Good.Local().Format(day)
	if al.Silent > 0 {
		text := plural(al.Silent, "document or photo has", "documents or photos have") + " changed although nothing wrote to them, so the disk may be failing"
		if al.First != "" {
			text += " (first: " + al.First + ")"
		}
		return text + ". The good versions are in the backup of " + good + "." + until + " that you have seen this."
	}
	var what []string
	if al.Gone > 0 {
		what = append(what, count(al.Gone)+" vanished")
	}
	if al.Change > 0 {
		what = append(what, count(al.Change)+" changed")
	}
	of := files(al.Files)
	switch {
	case al.Personal:
		of = count(al.Files) + " documents, photos and the like"
	case al.Source != "":
		of += " in " + al.Source
	}
	return fmt.Sprintf("Of %s, %s at once in the backup of %s. If that was not you, something may be destroying your files: restore from the backup of %s.%s that this was intended.",
		of, strings.Join(what, " and "), al.Time.Local().Format(day), good, until)
}

// DismissAlarm confirms that a suspicious change (ProblemSuspicious) was
// intended, so that old backups are cleaned up again.
func (a *App) DismissAlarm() error {
	return a.dismiss(func(s *state) { s.Alarm = nil })
}

// DismissVanished confirms that somebody has seen ProblemVanished.
func (a *App) DismissVanished() error {
	return a.dismiss(func(s *state) { s.Vanished = nil })
}

func (a *App) dismiss(edit func(*state)) error {
	err := a.updateState(edit)
	if err == nil {
		a.emitStatus()
	}
	return err
}

// vanished is kept until the user has seen it.
type vanished struct {
	repo.Vanished
	Time time.Time `json:"time"`
}

func (v *vanished) text() string {
	text := plural(int64(v.Count), "backup was", "backups were") + " deleted at the storage on or before " + v.Time.Local().Format("2 January") +
		", and not by Stowaway. Somebody may have your storage password, or a cleanup rule is set there. "
	switch {
	case v.Back == v.Count:
		return text + "Nothing is lost: this computer put everything back."
	case v.Back > 0:
		return text + fmt.Sprintf("This computer put %d back. A second copy may still have the others.", v.Back)
	}
	return text + "This computer could not put them back. A second copy may still have them."
}

func (a *App) onVanish(v repo.Vanished) {
	now := a.now()
	a.updateState(func(s *state) {
		if s.Vanished != nil {
			v.Count, v.Back = v.Count+s.Vanished.Count, v.Back+s.Vanished.Back
		}
		s.Vanished = &vanished{v, now}
	})
	a.emitStatus()
}
