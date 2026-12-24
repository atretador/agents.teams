// Package store persists broker state in SQLite: an append-only event log plus
// JSON snapshots of tasks, agents, approvals and questions, and channel posts.
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/atretador/agents.teams/internal/model"
)

type Store struct{ db *sql.DB }

const schema = `
PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY, ts INTEGER NOT NULL, type TEXT NOT NULL,
  agent TEXT, task TEXT, to_ TEXT, tier TEXT NOT NULL, data TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS events_ts ON events(ts);
CREATE INDEX IF NOT EXISTS events_to ON events(to_, seq);
CREATE INDEX IF NOT EXISTS events_agent ON events(agent, seq);
CREATE INDEX IF NOT EXISTS events_task ON events(task, seq);
CREATE TABLE IF NOT EXISTS objects (kind TEXT NOT NULL, id TEXT NOT NULL, updated INTEGER NOT NULL, data TEXT NOT NULL,
  PRIMARY KEY (kind, id));
CREATE TABLE IF NOT EXISTS posts (id INTEGER PRIMARY KEY, channel TEXT NOT NULL, author TEXT NOT NULL, text TEXT NOT NULL, ts INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS posts_channel ON posts(channel, id);
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
`

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	if err := migrate(db); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return &Store{db: db}, nil
}

// migrate adds what databases of earlier versions lack. An earlier version can still use the result.
func migrate(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('posts') WHERE name = 'project'`).Scan(&n); err != nil || n > 0 {
		return err
	}
	_, err := db.Exec(`ALTER TABLE posts ADD COLUMN project TEXT NOT NULL DEFAULT ''`)
	return err
}

func (s *Store) Close() error { return s.db.Close() }

// Tier of an event type: transcript events are large and pruned separately.
func Tier(typ string) string {
	switch typ {
	case "agent.text", "agent.tool", "agent.usage":
		return "transcript"
	}
	return "audit"
}

func (s *Store) LastSeq() int64 {
	var n sql.NullInt64
	s.db.QueryRow(`SELECT MAX(seq) FROM events`).Scan(&n)
	return n.Int64
}

func (s *Store) AppendEvent(e model.Event) error {
	_, err := s.db.Exec(`INSERT INTO events(seq, ts, type, agent, task, to_, tier, data) VALUES (?,?,?,?,?,?,?,?)`,
		e.Seq, e.TS.UnixMilli(), e.Type, e.Agent, e.Task, e.To, Tier(e.Type), string(e.Data))
	return err
}

type EventFilter struct {
	AfterSeq int64
	To       string
	Agent    string
	Task     string
	Types    []string
	Since    time.Time
	Limit    int
	Last     bool // return the last Limit events (still in ascending order)
}

func (s *Store) Events(f EventFilter) ([]model.Event, error) {
	q := `SELECT seq, ts, type, agent, task, to_, data FROM events WHERE seq > ?`
	args := []any{f.AfterSeq}
	if f.To != "" {
		q += ` AND to_ = ?`
		args = append(args, f.To)
	}
	if f.Agent != "" {
		q += ` AND agent = ?`
		args = append(args, f.Agent)
	}
	if f.Task != "" {
		q += ` AND task = ?`
		args = append(args, f.Task)
	}
	if !f.Since.IsZero() {
		q += ` AND ts >= ?`
		args = append(args, f.Since.UnixMilli())
	}
	if len(f.Types) > 0 {
		q += ` AND type IN (`
		for i, t := range f.Types {
			if i > 0 {
				q += ","
			}
			q += "?"
			args = append(args, t)
		}
		q += `)`
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 1000
	}
	if f.Last {
		q = `SELECT * FROM (` + q + ` ORDER BY seq DESC LIMIT ?) ORDER BY seq`
	} else {
		q += ` ORDER BY seq LIMIT ?`
	}
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Event{}
	for rows.Next() {
		var e model.Event
		var ts int64
		var agent, task, to sql.NullString
		var data string
		if err := rows.Scan(&e.Seq, &ts, &e.Type, &agent, &task, &to, &data); err != nil {
			return nil, err
		}
		e.TS = time.UnixMilli(ts)
		e.Agent, e.Task, e.To, e.Data = agent.String, task.String, to.String, json.RawMessage(data)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) Put(kind, id string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO objects(kind, id, updated, data) VALUES (?,?,?,?)
		ON CONFLICT(kind, id) DO UPDATE SET updated=excluded.updated, data=excluded.data`,
		kind, id, time.Now().UnixMilli(), string(b))
	return err
}

// All decodes every object of kind into fn.
func (s *Store) All(kind string, fn func(data []byte) error) error {
	rows, err := s.db.Query(`SELECT data FROM objects WHERE kind = ? ORDER BY updated`, kind)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return err
		}
		if err := fn([]byte(d)); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) AddPost(p *model.Post) error {
	res, err := s.db.Exec(`INSERT INTO posts(channel, author, project, text, ts) VALUES (?,?,?,?,?)`, p.Channel, p.Author, p.Project, p.Text, p.TS.UnixMilli())
	if err != nil {
		return err
	}
	p.ID, err = res.LastInsertId()
	return err
}

func (s *Store) Posts(channel string, sinceID int64, limit int) ([]model.Post, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT * FROM (SELECT id, channel, author, project, text, ts FROM posts WHERE channel = ? AND id > ? ORDER BY id DESC LIMIT ?) ORDER BY id`,
		channel, sinceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.Post{}
	for rows.Next() {
		var p model.Post
		var ts int64
		if err := rows.Scan(&p.ID, &p.Channel, &p.Author, &p.Project, &p.Text, &ts); err != nil {
			return nil, err
		}
		p.TS = time.UnixMilli(ts)
		out = append(out, p)
	}
	return out, rows.Err()
}

// RenameProject moves the posts of a renamed project along with it.
func (s *Store) RenameProject(from, to string) error {
	_, err := s.db.Exec(`UPDATE posts SET project = ? WHERE project = ?`, to, from)
	return err
}

func (s *Store) GetMeta(key string) string {
	var v string
	s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	return v
}

func (s *Store) SetMeta(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO meta(key, value) VALUES (?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// Prune deletes events of a tier older than cutoff, and for transcripts also
// done-task posts are kept (posts are audit). Returns rows deleted.
func (s *Store) Prune(tier string, cutoff time.Time) (int64, error) {
	res, err := s.db.Exec(`DELETE FROM events WHERE tier = ? AND ts < ?`, tier, cutoff.UnixMilli())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if tier == "audit" {
		r2, err := s.db.Exec(`DELETE FROM posts WHERE ts < ?`, cutoff.UnixMilli())
		if err == nil {
			m, _ := r2.RowsAffected()
			n += m
		}
	}
	return n, nil
}

func (s *Store) Vacuum() error { _, err := s.db.Exec(`VACUUM`); return err }

func (s *Store) SizeBytes() int64 {
	var pages, size int64
	s.db.QueryRow(`PRAGMA page_count`).Scan(&pages)
	s.db.QueryRow(`PRAGMA page_size`).Scan(&size)
	return pages * size
}
