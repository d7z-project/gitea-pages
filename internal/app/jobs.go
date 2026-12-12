package app

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/giteasync"
	"gopkg.d7z.net/middleware/queue"
)

const (
	publishTopic = "publish"
	resultsTopic = "results"
)

// StartSync restores local releases and starts synchronization and publication.
// With full set, the initial reconciliation must succeed before serving traffic.
func (a *App) StartSync(ctx context.Context, full bool) error {
	if a.preview {
		return errors.New("local preview has no remote source")
	}
	a.restore(ctx)
	if full {
		if err := a.syncSites(ctx, true); err != nil {
			return err
		}
	} else {
		a.trigger()
	}
	a.wg.Go(func() {
		delay := a.cfg.Gitea.SyncInterval
		for {
			timer := time.NewTimer(delay + time.Duration(rand.Int64N(int64(max(delay/8, 1)))))
			select {
			case <-a.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-a.wake:
				timer.Stop()
			}
			ctx, cancel := context.WithTimeout(a.ctx, 2*time.Minute)
			err := a.syncSites(ctx, false)
			cancel()
			if err != nil && a.ctx.Err() == nil {
				slog.Warn("pages sync failed", "error", err)
				delay = min(max(delay*2, time.Second), 10*time.Minute)
				var response *giteasync.APIError
				if errors.As(err, &response) {
					delay = max(delay, response.Retry)
				}
			} else {
				delay = a.cfg.Gitea.SyncInterval
			}
		}
	})
	for _, topic := range []string{publishTopic, publishTopic, resultsTopic} {
		a.wg.Go(func() { a.consume(topic) })
	}
	a.wg.Go(func() {
		reconcile := time.NewTicker(5 * time.Second)
		defer reconcile.Stop()
		gc := time.NewTicker(time.Minute)
		defer gc.Stop()
		a.collect()
		if !full {
			a.maintain()
		}
		for {
			select {
			case <-a.ctx.Done():
				return
			case <-reconcile.C:
				a.maintain()
			case <-gc.C:
				a.collect()
			}
		}
	})
	return nil
}

func (a *App) fresh(now time.Time) bool {
	age := now.Sub(a.syncState.Checked)
	return a.syncState.Generation != "" && age >= 0 && age < a.cfg.Gitea.OfflineGracePeriod
}

func (a *App) trigger() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *App) enqueue(topic string, id int64) {
	key := strconv.FormatInt(id, 10)
	if _, err := a.queue.Producer().Publish(a.ctx, topic, key, &queue.PublishOptions{DedupKey: key}); err != nil && a.ctx.Err() == nil {
		slog.Warn("enqueue failed", "topic", topic, "repo_id", id, "error", err)
	}
}

func (a *App) consume(topic string) {
	c := a.queue.Consumer()
	for a.ctx.Err() == nil {
		m, err := c.Consume(a.ctx, topic, &queue.ConsumeOptions{AckTimeout: 12 * time.Minute})
		if err != nil {
			if a.ctx.Err() != nil {
				return
			}
			slog.Warn("queue claim failed", "error", err)
			select {
			case <-a.ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if m == nil {
			continue
		}
		id, err := strconv.ParseInt(m.Body, 10, 64)
		if err != nil || id <= 0 {
			slog.Warn("discard invalid queue job", "topic", topic, "message_id", m.ID)
			id, err = 0, nil
		} else {
			ctx, cancel := context.WithTimeout(a.ctx, 10*time.Minute)
			if topic == resultsTopic {
				err = a.reportPublication(ctx, id)
			} else {
				err = a.publish(ctx, id)
			}
			cancel()
		}
		if err != nil && !errors.Is(err, errObsolete) {
			delay := time.Second * time.Duration(1<<min(m.Attempt, 7))
			var response *giteasync.APIError
			if errors.As(err, &response) {
				delay = max(delay, response.Retry)
			}
			if nackErr := m.Nack(a.ctx, delay); nackErr != nil && a.ctx.Err() == nil {
				slog.Warn("retry queue job", "topic", topic, "repo_id", id, "error", nackErr)
			}
			continue
		}
		if err := m.Ack(a.ctx); err != nil {
			if a.ctx.Err() == nil {
				slog.Warn("acknowledge queue job", "topic", topic, "repo_id", id, "error", err)
			}
			continue
		}
		if err := a.queue.Admin().Delete(a.ctx, topic, m.ID); err != nil && a.ctx.Err() == nil {
			slog.Warn("delete completed queue job", "topic", topic, "message_id", m.ID, "error", err)
		}
		if id != 0 && a.needsJob(topic, id) {
			a.enqueue(topic, id)
		}
	}
}

func (a *App) needsJob(topic string, id int64) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	s, ok := a.publicationSiteLocked(id)
	if !ok {
		return false
	}
	r := a.records[id]
	if topic == resultsTopic {
		return r.Applied == a.publicationTarget(s) && a.canReportLocked(r)
	}
	return r.Applied != a.publicationTarget(s)
}

func (a *App) maintain() {
	a.mu.Lock()
	now := time.Now()
	if a.started && !a.fresh(now) {
		a.started = false
		for id := range a.active {
			a.withdrawLocked(id)
		}
	}
	a.refreshRoutesLocked(now)
	if !a.readyLocked() {
		a.mu.Unlock()
		return
	}
	var publish, report []int64
	for id := range a.sites {
		site, eligible := a.publicationSiteLocked(id)
		if !eligible {
			continue
		}
		r := a.records[id]
		target := a.publicationTarget(site)
		if a.needsPublicationLocked(site, target) || a.restorableLocked(id) != nil {
			publish = append(publish, id)
		}
		if r.Applied != target {
			continue
		}
		if r.Pending == nil && r.Reported != nil && now.Sub(r.ReportedAt) > 5*time.Minute {
			r.Sequence++
			r.Pending = r.Reported
			if err := a.saveLocked(a.ctx, r); err != nil {
				slog.Warn("persist result reconciliation", "repo_id", id, "error", err)
				continue
			}
		}
		if a.canReportLocked(r) {
			report = append(report, id)
		}
	}
	a.mu.Unlock()
	for _, id := range publish {
		a.enqueue(publishTopic, id)
	}
	for _, id := range report {
		a.enqueue(resultsTopic, id)
	}
}
