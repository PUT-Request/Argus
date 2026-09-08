package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"argus/internal/model"
	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }
type Session struct {
	ID, Workspace, Mode, Title string
	Created                    string
}
type Agent struct {
	ID      string          `json:"id"`
	Session string          `json:"session"`
	Parent  string          `json:"parent"`
	Name    string          `json:"name"`
	Profile string          `json:"profile"`
	Task    string          `json:"task"`
	Status  string          `json:"status"`
	Result  string          `json:"result"`
	Files   []string        `json:"files"`
	Depends []string        `json:"depends"`
	Context []model.Message `json:"context"`
	Turns   int             `json:"turns"`
	Mail    []string        `json:"mail,omitempty"`
}
type ToolRun struct{ ID, Session, Agent, Name, Arguments, Status, Output string }
type Record struct {
	Seq               int64
	Agent, Kind, Text string
}

func ID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	fail := func(e error) (*Store, error) { db.Close(); return nil, e }
	for _, q := range []string{"PRAGMA journal_mode=WAL", "PRAGMA foreign_keys=ON", "PRAGMA busy_timeout=5000"} {
		if _, err = db.Exec(q); err != nil {
			return fail(err)
		}
	}
	var version int
	if err = db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return fail(err)
	}
	if version > 2 {
		return fail(fmt.Errorf("database schema %d is newer than this Argus", version))
	}
	if version == 0 {
		tx, e := db.Begin()
		if e != nil {
			return fail(e)
		}
		_, e = tx.Exec(`
CREATE TABLE sessions(id TEXT PRIMARY KEY, workspace TEXT NOT NULL, mode TEXT NOT NULL, title TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE agents(id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id), state BLOB NOT NULL);
CREATE TABLE messages(seq INTEGER PRIMARY KEY AUTOINCREMENT, agent_id TEXT NOT NULL REFERENCES agents(id), message BLOB NOT NULL);
CREATE TABLE events(seq INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL REFERENCES sessions(id), agent_id TEXT NOT NULL, kind TEXT NOT NULL, text TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE tools(id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id), agent_id TEXT NOT NULL REFERENCES agents(id), name TEXT NOT NULL, arguments TEXT NOT NULL, status TEXT NOT NULL, output TEXT NOT NULL);
CREATE TABLE summaries(seq INTEGER PRIMARY KEY AUTOINCREMENT, agent_id TEXT NOT NULL REFERENCES agents(id), text TEXT NOT NULL, created TEXT NOT NULL);
CREATE INDEX messages_agent ON messages(agent_id,seq);
CREATE INDEX events_session ON events(session_id,seq);
PRAGMA user_version=1;`)
		if e != nil {
			tx.Rollback()
			return fail(e)
		}
		if e = tx.Commit(); e != nil {
			return fail(e)
		}
	}
	if version < 2 {
		tx, err := db.Begin()
		if err != nil {
			return fail(err)
		}
		_, err = tx.Exec(`CREATE TABLE peer_messages(id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id), sender TEXT NOT NULL REFERENCES agents(id), recipient TEXT NOT NULL REFERENCES agents(id), kind TEXT NOT NULL, body TEXT NOT NULL, request_id TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE access_requests(id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id), state BLOB NOT NULL);
CREATE INDEX peer_messages_session ON peer_messages(session_id);
CREATE INDEX access_requests_session ON access_requests(session_id);
PRAGMA user_version=2;`)
		if err != nil {
			tx.Rollback()
			return fail(err)
		}
		if err = tx.Commit(); err != nil {
			return fail(err)
		}
	}
	_ = os.Chmod(path, 0600)
	return &Store{db: db}, nil
}
func (s *Store) Close() error { return s.db.Close() }
func (s *Store) NewSession(workspace string) (Session, error) {
	v := Session{ID: ID(), Workspace: workspace, Mode: "unrestricted", Title: "New session", Created: time.Now().UTC().Format(time.RFC3339)}
	_, e := s.db.Exec("INSERT INTO sessions VALUES(?,?,?,?,?)", v.ID, v.Workspace, v.Mode, v.Title, v.Created)
	return v, e
}
func (s *Store) Session(id string) (Session, error) {
	var v Session
	e := s.db.QueryRow("SELECT id,workspace,mode,title,created FROM sessions WHERE id=?", id).Scan(&v.ID, &v.Workspace, &v.Mode, &v.Title, &v.Created)
	return v, e
}
func (s *Store) Sessions(workspace string) ([]Session, error) {
	rows, e := s.db.Query("SELECT id,workspace,mode,title,created FROM sessions WHERE workspace=? ORDER BY created DESC", workspace)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var v Session
		if e = rows.Scan(&v.ID, &v.Workspace, &v.Mode, &v.Title, &v.Created); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) SetMode(id, mode string) error {
	_, e := s.db.Exec("UPDATE sessions SET mode=? WHERE id=?", mode, id)
	return e
}
func (s *Store) Title(id, title string) error {
	_, e := s.db.Exec("UPDATE sessions SET title=? WHERE id=?", title, id)
	return e
}

// Checkpoint atomically updates replay context and appends any original message or summary.
func (s *Store) Checkpoint(a Agent, message *model.Message, summary string) error {
	b, e := json.Marshal(a)
	if e != nil {
		return e
	}
	tx, e := s.db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if _, e = tx.Exec("INSERT INTO agents VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state", a.ID, a.Session, b); e != nil {
		return e
	}
	if message != nil {
		b, e = json.Marshal(message)
		if e != nil {
			return e
		}
		if _, e = tx.Exec("INSERT INTO messages(agent_id,message) VALUES(?,?)", a.ID, b); e != nil {
			return e
		}
	}
	if summary != "" {
		if _, e = tx.Exec("INSERT INTO summaries(agent_id,text,created) VALUES(?,?,?)", a.ID, summary, time.Now().UTC().Format(time.RFC3339)); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func (s *Store) Agents(session string) ([]Agent, error) {
	rows, e := s.db.Query("SELECT state FROM agents WHERE session_id=? ORDER BY rowid", session)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var b []byte
		var a Agent
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(b, &a); e != nil {
			return nil, e
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
func (s *Store) Messages(agent string) ([]model.Message, error) {
	rows, e := s.db.Query("SELECT message FROM messages WHERE agent_id=? ORDER BY seq", agent)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []model.Message
	for rows.Next() {
		var b []byte
		var m model.Message
		if e = rows.Scan(&b); e != nil {
			return nil, e
		}
		if e = json.Unmarshal(b, &m); e != nil {
			return nil, e
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
func (s *Store) Event(session, agent, kind, text string) error {
	_, err := s.AppendEvent(session, agent, kind, text)
	return err
}
func (s *Store) AppendEvent(session, agent, kind, text string) (int64, error) {
	result, err := s.db.Exec("INSERT INTO events(session_id,agent_id,kind,text,created) VALUES(?,?,?,?,?)", session, agent, kind, text, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}
func (s *Store) Events(session string) ([]Record, error) {
	rows, err := s.db.Query("SELECT seq,agent_id,kind,text FROM (SELECT seq,agent_id,kind,text FROM events WHERE session_id=? ORDER BY seq DESC LIMIT 2000) ORDER BY seq", session)
	return readRecords(rows, err)
}

// EventsAfter returns an ascending page of committed events for reliable UI catch-up.
func (s *Store) EventsAfter(session string, after int64, limit int) ([]Record, error) {
	if limit <= 0 || limit > 2000 {
		limit = 2000
	}
	rows, err := s.db.Query("SELECT seq,agent_id,kind,text FROM events WHERE session_id=? AND seq>? ORDER BY seq LIMIT ?", session, after, limit)
	return readRecords(rows, err)
}
func readRecords(rows *sql.Rows, err error) ([]Record, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var r Record
		if err := rows.Scan(&r.Seq, &r.Agent, &r.Kind, &r.Text); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) StartTool(v ToolRun) error {
	_, e := s.db.Exec("INSERT INTO tools VALUES(?,?,?,?,?,?,?)", v.ID, v.Session, v.Agent, v.Name, v.Arguments, "running", "")
	return e
}
func (s *Store) FinishTool(id, status, output string) error {
	_, e := s.db.Exec("UPDATE tools SET status=?,output=? WHERE id=?", status, output, id)
	return e
}
func (s *Store) Tool(id string) (ToolRun, error) {
	var v ToolRun
	e := s.db.QueryRow("SELECT id,session_id,agent_id,name,arguments,status,output FROM tools WHERE id=?", id).Scan(&v.ID, &v.Session, &v.Agent, &v.Name, &v.Arguments, &v.Status, &v.Output)
	return v, e
}
func (s *Store) Recover(session string) error {
	_, e := s.db.Exec("UPDATE tools SET status='uncertain',output='Interrupted: inspect effects before retrying; execution may have completed.' WHERE session_id=? AND status='running'", session)
	return e
}
