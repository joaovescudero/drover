package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/joaovescudero/drover/internal/model"
	"github.com/joaovescudero/drover/internal/protocol"
	"github.com/joaovescudero/drover/internal/queue"
	"github.com/joaovescudero/drover/internal/textutil"
)

func openQueue(col string) string { return col + " NOT IN (" + lit(queue.TerminalStates...) + ")" }

var queueSchema = `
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
  WHERE ` + openQueue("state") + `;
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

var ErrQueueAction = errors.New("queue action refused")

type QueueConfig struct {
	HoldLabels []string
	Route      func(model.Task) string
}

const queueCols = `id, project, parent_key, parent_title, parent_url, parent_run, state, problem, created_at, updated_at, synced_at`

func scanQueue(sc scanner) (*protocol.Queue, error) {
	var q protocol.Queue
	var c, u, synced int64
	err := sc.Scan(&q.ID, &q.Project, &q.ParentKey, &q.ParentTitle, &q.ParentURL, &q.ParentRun, &q.State, &q.Problem, &c, &u, &synced)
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

func (s *Store) CreateQueue(project, parentKey, title, url, parentRun, reason string) (*protocol.Queue, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	existing, err := queryOne(tx, scanQueue, `SELECT `+queueCols+` FROM queues WHERE project=? AND parent_key=? AND `+openQueue("state"), project, parentKey)
	if err == nil {
		if parentRun != "" && existing.ParentRun == "" {
			if _, err := tx.Exec(`UPDATE queues SET parent_run=? WHERE id=?`, parentRun, existing.ID); err != nil {
				return nil, false, err
			}
			if err := s.recordChange(tx, ChangeQueue, existing.ID); err != nil {
				return nil, false, err
			}
			if err := s.recordChange(tx, ChangeRun, parentRun); err != nil {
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
	now := s.Now().UnixMilli()
	if _, err := tx.Exec(`INSERT INTO queues (id, project, parent_key, parent_title, parent_url, parent_run, state, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?)`, id, project, parentKey, title, url, parentRun, queue.Proposed, now, now); err != nil {
		return nil, false, err
	}
	if err := insertQueueEvents(tx, id, now, []queue.Change{{To: queue.Proposed, Reason: reason}}); err != nil {
		return nil, false, err
	}
	if err := s.recordChange(tx, ChangeQueue, id); err != nil {
		return nil, false, err
	}
	if err := s.recordChange(tx, ChangeRun, parentRun); err != nil {
		return nil, false, err
	}
	if err := s.commit(tx); err != nil {
		return nil, false, err
	}
	q, err := s.GetQueue(id)
	return q, true, err
}

func (s *Store) QueueSummary(id string) (*protocol.Queue, error) {
	q, err := queryOne(s.db, scanQueue, `SELECT `+queueCols+` FROM queues WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	if q.Items, err = s.queueItems(q.ID); err != nil {
		return nil, err
	}
	return q, nil
}

func (s *Store) GetQueue(id string) (*protocol.Queue, error) {
	q, err := s.QueueSummary(id)
	if err != nil {
		return nil, err
	}
	q.Events, err = queryAll(s.db, func(sc scanner) (protocol.QueueEvent, error) {
		var e protocol.QueueEvent
		var ts int64
		err := sc.Scan(&e.ID, &ts, &e.Item, &e.From, &e.To, &e.Reason)
		e.TS = time.UnixMilli(ts).UTC()
		return e, err
	}, `SELECT id, ts, item_key, from_state, to_state, reason FROM queue_events WHERE queue_id=? ORDER BY id DESC LIMIT 300`, id)
	if err != nil {
		return nil, err
	}
	return q, nil
}

func (s *Store) queueItems(id string) ([]protocol.QueueItem, error) {
	items, err := queryAll(s.db, func(sc scanner) (protocol.QueueItem, error) {
		var it protocol.QueueItem
		var held, closed int
		if err := sc.Scan(&it.Key, &it.Title, &it.URL, &it.Position, &it.State, jsonCol(&it.BlockedBy), jsonCol(&it.OpenExternal),
			&held, &closed, &it.RunID, &it.RunStatus, &it.RunStep, &it.RunWaiting, &it.RunPR); err != nil {
			return it, err
		}
		it.BlockedBy = textutil.NonNil(it.BlockedBy)
		it.Held, it.Closed = held == 1, closed == 1
		return it, nil
	}, `SELECT i.key, i.title, i.url, i.position, i.state, i.blocked_by, i.open_external, i.held, i.closed, i.run_id,
		COALESCE(r.status,''), COALESCE(r.current_step,''), COALESCE(r.waiting_for,''), COALESCE(r.pr_url,'')
		FROM queue_items i LEFT JOIN runs r ON r.id = i.run_id
		WHERE i.queue_id=? ORDER BY i.position, i.key`, id)
	if items == nil && err == nil {
		items = []protocol.QueueItem{}
	}
	return items, err
}

func (s *Store) ListQueues(project string, all bool) ([]*protocol.Queue, error) {
	q := `SELECT ` + queueCols + ` FROM queues WHERE 1=1`
	var args []any
	if project != "" {
		q += ` AND project=?`
		args = append(args, project)
	}
	if !all {
		q += ` AND ` + openQueue("state")
	}
	out, err := queryAll(s.db, scanQueue, q+` ORDER BY created_at DESC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	for _, qq := range out {
		if qq.Items, err = s.queueItems(qq.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) OpenQueueTargets(project string) ([]protocol.QueueTarget, error) {
	return queryAll(s.db, func(sc scanner) (protocol.QueueTarget, error) {
		var t protocol.QueueTarget
		return t, sc.Scan(&t.ID, &t.ParentKey)
	}, `SELECT id, parent_key FROM queues WHERE project=? AND `+openQueue("state")+` ORDER BY created_at`, project)
}

func (s *Store) OpenQueues() (map[string]string, error) {
	type open struct{ id, project string }
	queues, err := queryAll(s.db, func(sc scanner) (open, error) {
		var o open
		return o, sc.Scan(&o.id, &o.project)
	}, `SELECT id, project FROM queues WHERE `+openQueue("state"))
	out := map[string]string{}
	for _, o := range queues {
		out[o.id] = o.project
	}
	return out, err
}

func (s *Store) QueuedTaskKeys(project string) (map[string]bool, error) {
	keys, err := queryAll(s.db, scanString, `SELECT q.parent_key FROM queues q WHERE q.project=? AND `+openQueue("q.state")+`
		UNION SELECT i.key FROM queue_items i JOIN queues q ON q.id=i.queue_id
		WHERE q.project=? AND `+openQueue("q.state")+` AND i.state <> `+lit(queue.ItemRemoved), project, project)
	out := map[string]bool{}
	for _, k := range keys {
		out[k] = true
	}
	return out, err
}

func (s *Store) QueueRefs(runIDs []string) (map[string]*protocol.QueueRef, error) {
	out := map[string]*protocol.QueueRef{}
	if len(runIDs) == 0 {
		return out, nil
	}
	var args []any
	ph := placeholders(runIDs, &args)
	q := `SELECT x.run_id, q.id, q.parent_key, q.state, x.parent, x.position,
		(SELECT COUNT(*) FROM queue_items c WHERE c.queue_id=q.id AND c.state<>` + lit(queue.ItemRemoved) + `),
		(SELECT COUNT(*) FROM queue_items c WHERE c.queue_id=q.id AND ` + in("c.state", queue.FinishedItemStates...) + `)
		FROM (SELECT run_id, queue_id, 0 AS parent, position FROM queue_items WHERE run_id IN (` + ph + `)
		      UNION ALL SELECT parent_run, id, 1, 0 FROM queues WHERE parent_run IN (` + ph + `)) x
		JOIN queues q ON q.id = x.queue_id ORDER BY q.created_at`
	type ref struct {
		runID string
		*protocol.QueueRef
	}
	refs, err := queryAll(s.db, func(sc scanner) (ref, error) {
		r := ref{QueueRef: &protocol.QueueRef{}}
		var parent int
		err := sc.Scan(&r.runID, &r.ID, &r.ParentKey, &r.State, &parent, &r.Position, &r.Total, &r.Done)
		r.Parent = parent == 1
		return r, err
	}, q, append(args, args...)...)
	for _, r := range refs {
		out[r.runID] = r.QueueRef
	}
	return out, err
}

func (s *Store) SyncQueue(id string, snap protocol.QueueSnapshot, cfg QueueConfig) error {
	return s.advanceQueue(id, cfg, nil, &snap)
}

func (s *Store) AdvanceQueue(id string, cfg QueueConfig) error {
	return s.advanceQueue(id, cfg, nil, nil)
}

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
	pq, err := queryOne(tx, scanQueue, `SELECT `+queueCols+` FROM queues WHERE id=?`, id)
	if err != nil {
		return nil, queueMeta{}, nil, err
	}
	q := &queue.Queue{ID: pq.ID, Project: pq.Project, ParentKey: pq.ParentKey, State: pq.State, Problem: pq.Problem}
	items, err := queryAll(tx, func(sc scanner) (*queue.Item, error) {
		it := &queue.Item{}
		var held, closed int
		if err := sc.Scan(&it.Key, &it.Position, &it.State, jsonCol(&it.Task), jsonCol(&it.BlockedBy), jsonCol(&it.OpenExternal),
			&held, &closed, &it.RunID); err != nil {
			return nil, err
		}
		it.Held, it.Closed = held == 1, closed == 1
		return it, nil
	}, `SELECT key, position, state, task_json, blocked_by, open_external, held, closed, run_id
		FROM queue_items WHERE queue_id=? ORDER BY position, key`, id)
	return q, queueMeta{pq.ParentTitle, pq.ParentURL}, items, err
}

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
	now := s.Now().UnixMilli()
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
		runID, err := s.startQueueItem(tx, q, it, cfg, now)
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
		if _, err := tx.Exec(`INSERT INTO queue_items (queue_id, key, position, state, title, url, task_json, blocked_by, open_external, held, closed, run_id, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(queue_id, key) DO UPDATE SET position=excluded.position, state=excluded.state, title=excluded.title,
			  url=excluded.url, task_json=excluded.task_json, blocked_by=excluded.blocked_by, open_external=excluded.open_external,
			  held=excluded.held, closed=excluded.closed, run_id=excluded.run_id,
			  updated_at=CASE WHEN queue_items.state<>excluded.state THEN excluded.updated_at ELSE queue_items.updated_at END`,
			id, it.Key, it.Position, it.State, it.Task.Title, it.Task.URL, jsonCol(it.Task),
			jsonCol(textutil.NonNil(it.BlockedBy)), jsonCol(textutil.NonNil(it.OpenExternal)),
			b2i(it.Held), b2i(it.Closed), it.RunID, now); err != nil {
			return err
		}
		if snap != nil && it.RunID != "" {
			if goos, err := model.RequiredOS(it.Task.Labels); err == nil {
				res, err := tx.Exec(`UPDATE runs SET requires_os=? WHERE id=? AND status=`+lit(model.StatusQueued)+` AND requires_os<>?`, goos, it.RunID, goos)
				if err != nil {
					return err
				}
				if n, _ := res.RowsAffected(); n > 0 {
					if err := s.recordChange(tx, ChangeRun, it.RunID); err != nil {
						return err
					}
				}
			}
		}
	}
	if err := insertQueueEvents(tx, id, now, changes); err != nil {
		return err
	}
	if err := s.recordChange(tx, ChangeQueue, id); err != nil {
		return err
	}
	return s.commit(tx)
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

func queueRunFacts(tx *sql.Tx, project string, items map[string]*queue.Item) (map[string]queue.Run, error) {
	out := map[string]queue.Run{}
	for key, it := range items {
		r, err := activeRunForTask(tx, project, key)
		if errors.Is(err, ErrNotFound) && it != nil && it.RunID != "" {
			r, err = getRun(tx, it.RunID)
		}
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[key] = queue.Run{ID: r.ID, Status: r.Status}
	}
	return out, nil
}

func (s *Store) startQueueItem(tx *sql.Tx, q *queue.Queue, it *queue.Item, cfg QueueConfig, now int64) (string, error) {
	t := it.Task
	if t.Key == "" {
		t.Key = it.Key
	}
	repo := ""
	if cfg.Route != nil {
		repo = cfg.Route(t)
	}
	runID, err := s.insertRun(tx, NewRun{Project: q.Project, Task: t, Repo: repo, Status: model.StatusQueued}, false)
	if err != nil {
		return "", fmt.Errorf("queue %s: item %s: %w", q.ID, t.Key, err)
	}
	msg := fmt.Sprintf("started by queue %s (sub-task %d of %s)", q.ID, it.Position, q.ParentKey)
	if err := s.insertEvent(tx, runID, protocol.Event{TS: time.UnixMilli(now), Kind: protocol.EventInfo, Message: msg}); err != nil {
		return "", err
	}
	return runID, nil
}
