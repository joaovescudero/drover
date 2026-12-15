package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/queue"
)

const queueSchema = `
CREATE TABLE IF NOT EXISTS queues (
  id TEXT PRIMARY KEY,
  project TEXT NOT NULL,
  parent_key TEXT NOT NULL,
  parent_title TEXT NOT NULL DEFAULT '',
  parent_url TEXT NOT NULL DEFAULT '',
  parent_run TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  problem TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  synced_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS queues_open_parent ON queues(project, parent_key)
  WHERE state NOT IN ('done','cancelled');
CREATE INDEX IF NOT EXISTS queues_parent_run ON queues(parent_run);
CREATE TABLE IF NOT EXISTS queue_items (
  queue_id TEXT NOT NULL,
  key TEXT NOT NULL,
  position INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',
  url TEXT NOT NULL DEFAULT '',
  task_json TEXT NOT NULL DEFAULT '',
  blocked_by TEXT NOT NULL DEFAULT '[]',
  open_external TEXT NOT NULL DEFAULT '[]',
  held INTEGER NOT NULL DEFAULT 0,
  closed INTEGER NOT NULL DEFAULT 0,
  run_id TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (queue_id, key)
);
CREATE INDEX IF NOT EXISTS queue_items_run ON queue_items(run_id);
CREATE TABLE IF NOT EXISTS queue_events (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  queue_id TEXT NOT NULL,
  ts INTEGER NOT NULL,
  item_key TEXT NOT NULL DEFAULT '',
  from_state TEXT NOT NULL DEFAULT '',
  to_state TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS queue_events_queue ON queue_events(queue_id, id);
`

// ErrQueueAction wraps an operator action the state machine refused.
var ErrQueueAction = errors.New("queue action refused")

// QueueConfig is what advancing a queue needs from its project's config.
type QueueConfig struct {
	HoldLabels []string
	// Route picks the repo of a new item run ("" lets the worker route it).
	Route func(model.Task) string
}

const queueCols = `id, project, parent_key, parent_title, parent_url, parent_run, state, problem, created_at, updated_at, synced_at`

func scanQueue(sc interface{ Scan(...any) error }) (*protocol.Queue, error) {
	var q protocol.Queue
	var c, u, synced int64
	err := sc.Scan(&q.ID, &q.Project, &q.ParentKey, &q.ParentTitle, &q.ParentURL, &q.ParentRun, &q.State, &q.Problem, &c, &u, &synced)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	q.CreatedAt, q.UpdatedAt = time.UnixMilli(c).UTC(), time.UnixMilli(u).UTC()
	if synced > 0 {
		t := time.UnixMilli(synced).UTC()
		q.SyncedAt = &t
	}
	q.Items = []protocol.QueueItem{}
	return &q, nil
}

// CreateQueue opens a queue for a parent task in the proposed state, or
// returns the open queue that already exists for it (created false). Its
// items come from the next tracker read (SyncQueue).
func (s *Store) CreateQueue(project, parentKey, title, url, parentRun, reason string) (*protocol.Queue, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	existing, err := scanQueue(tx.QueryRow(`SELECT `+queueCols+` FROM queues WHERE project=? AND parent_key=? AND state NOT IN ('done','cancelled')`, project, parentKey))
	if err == nil {
		if parentRun != "" && existing.ParentRun == "" {
			if _, err := tx.Exec(`UPDATE queues SET parent_run=? WHERE id=?`, parentRun, existing.ID); err != nil {
				return nil, false, err
			}
			// the parent run's queue ref (GET /api/runs) changed too
			if err := recordChange(tx, ChangeQueue, existing.ID); err != nil {
				return nil, false, err
			}
			if err := recordChange(tx, ChangeRun, parentRun); err != nil {
				return nil, false, err
			}
		}
		if err := s.commit(tx); err != nil {
			return nil, false, err
		}
		q, err := s.GetQueue(existing.ID)
		return q, false, err
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	id := "q" + newID()
	now := time.Now().UnixMilli()
	if _, err := tx.Exec(`INSERT INTO queues (id, project, parent_key, parent_title, parent_url, parent_run, state, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?)`, id, project, parentKey, title, url, parentRun, queue.Proposed, now, now); err != nil {
		return nil, false, err
	}
	if err := insertQueueEvents(tx, id, now, []queue.Change{{To: queue.Proposed, Reason: reason}}); err != nil {
		return nil, false, err
	}
	if err := recordChange(tx, ChangeQueue, id); err != nil {
		return nil, false, err
	}
	if err := recordChange(tx, ChangeRun, parentRun); err != nil {
		return nil, false, err
	}
	if err := s.commit(tx); err != nil {
		return nil, false, err
	}
	q, err := s.GetQueue(id)
	return q, true, err
}

// GetQueue returns a queue with its items (and their runs) and history.
func (s *Store) GetQueue(id string) (*protocol.Queue, error) {
	q, err := scanQueue(s.db.QueryRow(`SELECT `+queueCols+` FROM queues WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	if q.Items, err = s.queueItems(q.ID); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT id, ts, item_key, from_state, to_state, reason FROM queue_events WHERE queue_id=? ORDER BY id DESC LIMIT 300`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var e protocol.QueueEvent
		var ts int64
		if err := rows.Scan(&e.ID, &ts, &e.Item, &e.From, &e.To, &e.Reason); err != nil {
			return nil, err
		}
		e.TS = time.UnixMilli(ts).UTC()
		q.Events = append(q.Events, e)
	}
	return q, rows.Err()
}

func (s *Store) queueItems(id string) ([]protocol.QueueItem, error) {
	rows, err := s.db.Query(`SELECT i.key, i.title, i.url, i.position, i.state, i.blocked_by, i.open_external, i.held, i.closed, i.run_id,
		COALESCE(r.status,''), COALESCE(r.current_step,''), COALESCE(r.waiting_for,''), COALESCE(r.pr_url,'')
		FROM queue_items i LEFT JOIN runs r ON r.id = i.run_id
		WHERE i.queue_id=? ORDER BY i.position, i.key`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.QueueItem{}
	for rows.Next() {
		var it protocol.QueueItem
		var bb, oe string
		var held, closed int
		if err := rows.Scan(&it.Key, &it.Title, &it.URL, &it.Position, &it.State, &bb, &oe, &held, &closed, &it.RunID,
			&it.RunStatus, &it.RunStep, &it.RunWaiting, &it.RunPR); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(bb), &it.BlockedBy)
		json.Unmarshal([]byte(oe), &it.OpenExternal)
		if it.BlockedBy == nil {
			it.BlockedBy = []string{}
		}
		it.Held, it.Closed = held == 1, closed == 1
		out = append(out, it)
	}
	return out, rows.Err()
}

// ListQueues returns queues with their items, newest first. Without all,
// only open ones (not done or cancelled).
func (s *Store) ListQueues(project string, all bool) ([]*protocol.Queue, error) {
	q := `SELECT ` + queueCols + ` FROM queues WHERE 1=1`
	var args []any
	if project != "" {
		q += ` AND project=?`
		args = append(args, project)
	}
	if !all {
		q += ` AND state NOT IN ('done','cancelled')`
	}
	q += ` ORDER BY created_at DESC LIMIT 200`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	var out []*protocol.Queue
	for rows.Next() {
		qq, err := scanQueue(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, qq)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, qq := range out {
		if qq.Items, err = s.queueItems(qq.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// OpenQueueTargets lists open queues of a project, for the worker to read.
func (s *Store) OpenQueueTargets(project string) ([]protocol.QueueTarget, error) {
	rows, err := s.db.Query(`SELECT id, parent_key FROM queues WHERE project=? AND state NOT IN ('done','cancelled') ORDER BY created_at`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.QueueTarget
	for rows.Next() {
		var t protocol.QueueTarget
		if err := rows.Scan(&t.ID, &t.ParentKey); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// OpenQueues lists (id, project) of every open queue.
func (s *Store) OpenQueues() (map[string]string, error) {
	rows, err := s.db.Query(`SELECT id, project FROM queues WHERE state NOT IN ('done','cancelled')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, p string
		if err := rows.Scan(&id, &p); err != nil {
			return nil, err
		}
		out[id] = p
	}
	return out, rows.Err()
}

// QueuedTaskKeys returns the task keys owned by open queues of a project
// (parents and items that have not left): intake leaves them to the queue.
func (s *Store) QueuedTaskKeys(project string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT q.parent_key FROM queues q WHERE q.project=? AND q.state NOT IN ('done','cancelled')
		UNION SELECT i.key FROM queue_items i JOIN queues q ON q.id=i.queue_id
		WHERE q.project=? AND q.state NOT IN ('done','cancelled') AND i.state <> 'removed'`, project, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out[k] = true
	}
	return out, rows.Err()
}

// QueueRefs maps run ids to the queue they belong to (item runs) or proposed
// (parent runs).
func (s *Store) QueueRefs(runIDs []string) (map[string]*protocol.QueueRef, error) {
	out := map[string]*protocol.QueueRef{}
	if len(runIDs) == 0 {
		return out, nil
	}
	var args []any
	ph := placeholders(runIDs, &args)
	q := `SELECT x.run_id, q.id, q.parent_key, q.state, x.parent, x.position,
		(SELECT COUNT(*) FROM queue_items c WHERE c.queue_id=q.id AND c.state<>'removed'),
		(SELECT COUNT(*) FROM queue_items c WHERE c.queue_id=q.id AND c.state IN ('done','skipped'))
		FROM (SELECT run_id, queue_id, 0 AS parent, position FROM queue_items WHERE run_id IN (` + ph + `)
		      UNION ALL SELECT parent_run, id, 1, 0 FROM queues WHERE parent_run IN (` + ph + `)) x
		JOIN queues q ON q.id = x.queue_id ORDER BY q.created_at`
	args = append(args, args...)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var runID string
		var parent int
		r := &protocol.QueueRef{}
		if err := rows.Scan(&runID, &r.ID, &r.ParentKey, &r.State, &parent, &r.Position, &r.Total, &r.Done); err != nil {
			return nil, err
		}
		r.Parent = parent == 1
		out[runID] = r // newest queue wins
	}
	return out, rows.Err()
}

// SyncQueue applies a worker's tracker read to a queue and advances it.
func (s *Store) SyncQueue(id string, snap protocol.QueueSnapshot, cfg QueueConfig) error {
	return s.advanceQueue(id, cfg, nil, &snap)
}

// AdvanceQueue re-derives a queue from its runs (no tracker read) and starts
// the items that became free.
func (s *Store) AdvanceQueue(id string, cfg QueueConfig) error {
	return s.advanceQueue(id, cfg, nil, nil)
}

// ActQueue applies an operator action (queue.Action*) and advances the
// queue. A refused action returns an error wrapping ErrQueueAction.
func (s *Store) ActQueue(id, action, item, reason string, cfg QueueConfig) error {
	return s.advanceQueue(id, cfg, func(q *queue.Queue, items []*queue.Item) ([]queue.Change, error) {
		ch, err := queue.Act(q, items, action, item, reason)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrQueueAction, err)
		}
		return ch, nil
	}, nil)
}

type queueMeta struct {
	title, url string
}

func loadQueue(tx *sql.Tx, id string) (*queue.Queue, queueMeta, []*queue.Item, error) {
	pq, err := scanQueue(tx.QueryRow(`SELECT `+queueCols+` FROM queues WHERE id=?`, id))
	if err != nil {
		return nil, queueMeta{}, nil, err
	}
	q := &queue.Queue{ID: pq.ID, Project: pq.Project, ParentKey: pq.ParentKey, State: pq.State, Problem: pq.Problem}
	rows, err := tx.Query(`SELECT key, position, state, task_json, blocked_by, open_external, held, closed, run_id
		FROM queue_items WHERE queue_id=? ORDER BY position, key`, id)
	if err != nil {
		return nil, queueMeta{}, nil, err
	}
	defer rows.Close()
	var items []*queue.Item
	for rows.Next() {
		it := &queue.Item{}
		var tj, bb, oe string
		var held, closed int
		if err := rows.Scan(&it.Key, &it.Position, &it.State, &tj, &bb, &oe, &held, &closed, &it.RunID); err != nil {
			return nil, queueMeta{}, nil, err
		}
		json.Unmarshal([]byte(tj), &it.Task)
		json.Unmarshal([]byte(bb), &it.BlockedBy)
		json.Unmarshal([]byte(oe), &it.OpenExternal)
		it.Held, it.Closed = held == 1, closed == 1
		items = append(items, it)
	}
	return q, queueMeta{pq.ParentTitle, pq.ParentURL}, items, rows.Err()
}

// advanceQueue is the only writer of queue state: in one transaction it
// loads the queue, applies act (an operator action), reconciles it with the
// tracker read (snap) and the runs, starts the free items and records every
// change in queue_events. Any refused transition rolls everything back.
func (s *Store) advanceQueue(id string, cfg QueueConfig, act func(*queue.Queue, []*queue.Item) ([]queue.Change, error), snap *protocol.QueueSnapshot) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	q, meta, items, err := loadQueue(tx, id)
	if err != nil {
		return err
	}
	if queue.QueueTerminal(q.State) {
		if act != nil {
			return fmt.Errorf("%w: queue %s is %s", ErrQueueAction, id, q.State)
		}
		return nil
	}
	prevState, prevProblem := q.State, q.Problem
	var changes []queue.Change
	if act != nil {
		ch, err := act(q, items)
		if err != nil {
			return err
		}
		changes = append(changes, ch...)
	}
	facts := queue.Facts{HoldLabels: cfg.HoldLabels}
	keys := map[string]*queue.Item{}
	for _, it := range items {
		keys[it.Key] = it
	}
	now := time.Now().UnixMilli()
	synced := int64(0)
	if snap != nil {
		facts.Fresh, facts.Children = true, snap.Children
		for _, c := range snap.Children {
			if keys[c.Task.Key] == nil {
				keys[c.Task.Key] = nil
			}
		}
		if snap.Parent.Title != "" {
			meta.title = snap.Parent.Title
		}
		if snap.Parent.URL != "" {
			meta.url = snap.Parent.URL
		}
		synced = now
	}
	if facts.Runs, err = queueRunFacts(tx, q.Project, keys); err != nil {
		return err
	}
	items, ch, err := queue.Reconcile(q, items, facts)
	changes = append(changes, ch...)
	if err != nil {
		return err
	}
	for _, it := range queue.Startable(q, items) {
		runID, err := startQueueItem(tx, q, it, cfg, now)
		if err != nil {
			return err
		}
		c, err := queue.Started(q, it, runID, "run "+runID+" created")
		if err != nil {
			return err
		}
		changes = append(changes, c)
	}
	if len(changes) == 0 && snap == nil && q.State == prevState && q.Problem == prevProblem {
		return nil
	}
	if _, err := tx.Exec(`UPDATE queues SET state=?, problem=?, parent_title=?, parent_url=?, updated_at=?,
		synced_at=CASE WHEN ?>0 THEN ? ELSE synced_at END WHERE id=?`,
		q.State, q.Problem, meta.title, meta.url, now, synced, synced, id); err != nil {
		return err
	}
	for _, it := range items {
		tj, _ := json.Marshal(it.Task)
		bb, _ := json.Marshal(nonNil(it.BlockedBy))
		oe, _ := json.Marshal(nonNil(it.OpenExternal))
		if _, err := tx.Exec(`INSERT INTO queue_items (queue_id, key, position, state, title, url, task_json, blocked_by, open_external, held, closed, run_id, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(queue_id, key) DO UPDATE SET position=excluded.position, state=excluded.state, title=excluded.title,
			  url=excluded.url, task_json=excluded.task_json, blocked_by=excluded.blocked_by, open_external=excluded.open_external,
			  held=excluded.held, closed=excluded.closed, run_id=excluded.run_id,
			  updated_at=CASE WHEN queue_items.state<>excluded.state THEN excluded.updated_at ELSE queue_items.updated_at END`,
			id, it.Key, it.Position, it.State, it.Task.Title, it.Task.URL, string(tj), string(bb), string(oe),
			b2i(it.Held), b2i(it.Closed), it.RunID, now); err != nil {
			return err
		}
		// A fresh tracker read also refreshes the OS requirement of the
		// item's run while it still waits in the queue. A label that became
		// invalid is left to the worker's check at the start of the run.
		if snap != nil && it.RunID != "" {
			if goos, err := model.RequiredOS(it.Task.Labels); err == nil {
				res, err := tx.Exec(`UPDATE runs SET requires_os=? WHERE id=? AND status='queued' AND requires_os<>?`, goos, it.RunID, goos)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					if err := recordChange(tx, ChangeRun, it.RunID); err != nil {
						return err
					}
				}
			}
		}
	}
	if err := insertQueueEvents(tx, id, now, changes); err != nil {
		return err
	}
	if err := recordChange(tx, ChangeQueue, id); err != nil {
		return err
	}
	return s.commit(tx)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func insertQueueEvents(tx *sql.Tx, id string, now int64, changes []queue.Change) error {
	for _, c := range changes {
		if _, err := tx.Exec(`INSERT INTO queue_events (queue_id, ts, item_key, from_state, to_state, reason) VALUES (?,?,?,?,?,?)`,
			id, now, c.Item, c.From, c.To, c.Reason); err != nil {
			return err
		}
	}
	return nil
}

// queueRunFacts returns, per item key, the run to follow: the task's active
// run if there is one (a run started by hand or retried counts), else the
// run linked before.
func queueRunFacts(tx *sql.Tx, project string, items map[string]*queue.Item) (map[string]queue.Run, error) {
	out := map[string]queue.Run{}
	for key, it := range items {
		var r queue.Run
		err := tx.QueryRow(`SELECT id, status FROM runs WHERE project=? AND task_key=? AND status IN ('pending','queued','running')
			ORDER BY created_at DESC LIMIT 1`, project, key).Scan(&r.ID, &r.Status)
		if errors.Is(err, sql.ErrNoRows) && it != nil && it.RunID != "" {
			err = tx.QueryRow(`SELECT id, status FROM runs WHERE id=?`, it.RunID).Scan(&r.ID, &r.Status)
		}
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[key] = r
	}
	return out, nil
}

// startQueueItem creates the queued run of a free item (and marks the task
// seen, so intake never starts it a second time).
func startQueueItem(tx *sql.Tx, q *queue.Queue, it *queue.Item, cfg QueueConfig, now int64) (string, error) {
	t := it.Task
	if t.Key == "" {
		t.Key = it.Key
	}
	repo := ""
	if cfg.Route != nil {
		repo = cfg.Route(t)
	}
	tj, _ := json.Marshal(t)
	if _, err := tx.Exec(`INSERT OR IGNORE INTO seen_tasks (project, task_key, first_seen) VALUES (?,?,?)`, q.Project, t.Key, now); err != nil {
		return "", err
	}
	runID, err := insertRun(tx, q.Project, t.Key, t.Title, t.URL, repo, protocol.StatusQueued, tj)
	if err != nil {
		return "", err
	}
	if runID == "" {
		return "", fmt.Errorf("queue %s: item %s already has an active run", q.ID, t.Key)
	}
	msg := fmt.Sprintf("started by queue %s (sub-task %d of %s)", q.ID, it.Position, q.ParentKey)
	if _, err := tx.Exec(`INSERT INTO events (run_id, ts, step, kind, message) VALUES (?,?,?,?,?)`, runID, now, "", "info", msg); err != nil {
		return "", err
	}
	return runID, nil
}
