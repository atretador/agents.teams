package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/atretador/agents.teams/internal/model"
)

// A database written before posts had a project opens, keeps its posts and takes new ones, and the
// version that wrote it can still use it afterwards.
func TestPostsFromBeforeProjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	const insertOld = `INSERT INTO posts(channel, author, text, ts) VALUES ('ops', 'claude-1', ?, 1000)`
	for _, q := range []string{
		`CREATE TABLE posts (id INTEGER PRIMARY KEY, channel TEXT NOT NULL, author TEXT NOT NULL, text TEXT NOT NULL, ts INTEGER NOT NULL)`,
		`INSERT INTO posts(channel, author, text, ts) VALUES ('ops', 'claude-1', 'from before', 1000)`,
	} {
		if _, err := old.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	for range 2 { // opening it again must not add the column again
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.AddPost(&model.Post{Channel: "ops", Author: "claude-2", Project: "game", Text: "new", TS: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(insertOld, "from the old version again"); err != nil {
		t.Fatalf("the old version can no longer post: %v", err)
	}
	if err := s.RenameProject("game", "Game 2"); err != nil {
		t.Fatal(err)
	}
	ps, err := s.Posts("ops", 0, 10)
	if err != nil || len(ps) != 3 || ps[0].Project != "" || ps[0].Text != "from before" || ps[1].Project != "Game 2" || ps[2].Project != "" {
		t.Fatalf("posts = %+v %v", ps, err)
	}
}
