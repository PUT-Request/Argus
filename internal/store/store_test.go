package store

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"argus/internal/model"
)

func TestPersistenceArchiveAndRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.NewSession("/workspace")
	if err != nil {
		t.Fatal(err)
	}
	m := model.Text("assistant", "text")
	m.Reasoning = json.RawMessage(`"reasoning\n雪"`)
	a := Agent{ID: "a", Session: session.ID, Status: "running", Context: []model.Message{m}}
	if err = s.Checkpoint(a, &m, ""); err != nil {
		t.Fatal(err)
	}
	a.Context = []model.Message{model.Text("user", "summary")}
	if err = s.Checkpoint(a, nil, "generated summary"); err != nil {
		t.Fatal(err)
	}
	if err = s.StartTool(ToolRun{ID: "call", Session: session.ID, Agent: a.ID, Name: "shell", Arguments: `{"command":"do work"}`}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Recover(session.ID); err != nil {
		t.Fatal(err)
	}
	run, err := s.Tool("call")
	if err != nil || run.Status != "uncertain" {
		t.Fatalf("%+v %v", run, err)
	}
	archive, err := s.Messages(a.ID)
	if err != nil || len(archive) != 1 || string(archive[0].Reasoning) != string(m.Reasoning) {
		t.Fatalf("archive changed: %+v %v", archive, err)
	}
	agents, err := s.Agents(session.ID)
	if err != nil || agents[0].Context[0].Text() != "summary" {
		t.Fatal(agents, err)
	}
}

func TestEventSequencePaginationIsSessionScoped(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, _ := s.NewSession("/workspace")
	second, _ := s.NewSession("/workspace")
	one, err := s.AppendEvent(first.ID, "agent", "message", "one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(second.ID, "other", "message", "unrelated"); err != nil {
		t.Fatal(err)
	}
	two, err := s.AppendEvent(first.ID, "agent", "message", "two")
	if err != nil {
		t.Fatal(err)
	}
	records, err := s.EventsAfter(first.ID, 0, 1)
	if err != nil || len(records) != 1 || records[0].Seq != one {
		t.Fatalf("first page: %+v %v", records, err)
	}
	records, err = s.EventsAfter(first.ID, one, 1)
	if err != nil || len(records) != 1 || records[0].Seq != two {
		t.Fatalf("second page: %+v %v", records, err)
	}
	records, err = s.EventsAfter(first.ID, two, 1)
	if err != nil || len(records) != 0 {
		t.Fatalf("empty page: %+v %v", records, err)
	}
	records, err = s.Events(first.ID)
	if err != nil || len(records) != 2 || records[0].Seq != one || records[1].Seq != two {
		t.Fatalf("history: %+v %v", records, err)
	}
}
