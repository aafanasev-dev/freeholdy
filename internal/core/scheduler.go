package core

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/cron"
	"github.com/aafanasev-dev/freeholdy/internal/db"
	"github.com/aafanasev-dev/freeholdy/internal/jobs"
	"github.com/aafanasev-dev/freeholdy/internal/models"
)

// The timer half of automatic backups — the port of backup_scheduler.py. One goroutine
// wakes on each minute boundary and fires every config whose cron expression came due
// since its last_run_at. A config that has never run only gets a baseline stamped (so
// saving "daily at 03:00" in the afternoon does not back up at once); a window missed
// while the server was down fires once on the next boot, within a 25 h catch-up window.

const catchupWindow = 25 * time.Hour

var (
	schedMu   sync.Mutex
	schedStop chan struct{}
	schedDone chan struct{}
)

// IsDue reports whether expr came due after lastRun (zero = never ran → false).
func IsDue(expr string, lastRun, now time.Time) bool {
	if lastRun.IsZero() {
		return false
	}
	s, err := cron.Parse(expr)
	if err != nil {
		return false
	}
	prev := s.Prev(now)
	if now.Sub(prev) > catchupWindow {
		return false
	}
	return prev.After(lastRun)
}

func isoSeconds(t time.Time) string { return t.Format("2006-01-02T15:04:05") }

// Tick fires every due schedule; returns how many backups were started.
func Tick(now time.Time) int {
	configs, err := models.EnabledScheduledConfigs(DB)
	if err != nil {
		log.Printf("Backup scheduler tick failed: %v", err)
		return 0
	}
	started := 0
	for _, c := range configs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					reportScheduleError(c, fmt.Errorf("%v", r))
				}
			}()
			expr := strings.TrimSpace(deref(c.ScheduleCron))
			if expr == "" || !cron.Valid(expr) {
				return
			}
			stamp := db.Time{Time: now.UTC().Truncate(time.Microsecond)}
			if !c.LastRunAt.Valid() {
				c.LastRunAt = stamp
				c.LastMessage = fmt.Sprintf("schedule armed at %s — first backup at the next scheduled time", isoSeconds(now))
				if err := c.Save(DB); err != nil {
					reportScheduleError(c, err)
				}
				return
			}
			if !IsDue(expr, c.LastRunAt.Time, now) {
				return
			}
			var p *models.Project
			if c.ProjectID != nil {
				p, _ = models.GetProjectByID(DB, *c.ProjectID)
			}
			if job := jobs.Get(CreateJobKey(ScopeName(p))); job != nil && job.Status() == jobs.Running {
				return
			}
			c.LastRunAt = stamp
			c.LastStatus = strPtr("ok")
			c.LastMessage = "scheduled backup started at " + isoSeconds(now)
			if err := c.Save(DB); err != nil {
				reportScheduleError(c, err)
				return
			}
			if _, err := CreateBackup(c.ProjectID, "scheduled", nil, nil, nil, nil); err != nil {
				reportScheduleError(c, err)
				return
			}
			started++
			label := "the database"
			if p != nil {
				label = p.Name
			}
			log.Printf("Scheduled backup started for %s", label)
		}()
	}
	return started
}

func reportScheduleError(c *models.BackupConfig, err error) {
	log.Printf("Scheduled backup for config %d failed to start: %v", c.ID, err)
	msg := err.Error()
	if len(msg) > 2000 {
		msg = msg[:2000]
	}
	if fresh, _ := models.GetBackupConfigByID(DB, c.ID); fresh != nil {
		fresh.LastStatus = strPtr("error")
		fresh.LastMessage = msg
		fresh.Save(DB)
	}
}

// StartScheduler starts the scheduler goroutine (idempotent).
func StartScheduler() {
	schedMu.Lock()
	defer schedMu.Unlock()
	if schedStop != nil {
		return
	}
	stop, done := make(chan struct{}), make(chan struct{})
	schedStop, schedDone = stop, done
	go func() {
		defer close(done)
		for {
			now := time.Now().UTC()
			delay := time.Minute - time.Duration(now.Second())*time.Second - time.Duration(now.Nanosecond())
			if delay < time.Second {
				delay = time.Second
			}
			select {
			case <-stop:
				return
			case <-time.After(delay):
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						log.Printf("Backup scheduler tick failed: %v", r)
					}
				}()
				Tick(time.Now().UTC())
				checkLowDisk()
			}()
		}
	}()
	log.Printf("Backup scheduler started (tick 60s)")
}

// StopScheduler stops it, waiting up to timeout.
func StopScheduler(timeout time.Duration) {
	schedMu.Lock()
	stop, done := schedStop, schedDone
	schedStop, schedDone = nil, nil
	schedMu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(timeout):
	}
}
