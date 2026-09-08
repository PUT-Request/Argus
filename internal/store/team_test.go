package store

import (
	"path/filepath"
	"testing"
)

func TestTeamMigrationAndAtomicMailbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	session, err := s.NewSession("/workspace")
	if err != nil {
		t.Fatal(err)
	}
	a := Agent{ID: "owner", Session: session.ID}
	b := Agent{ID: "reader", Session: session.ID}
	for _, agent := range []Agent{a, b} {
		if err = s.Checkpoint(agent, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	// Recreate the pre-team schema while retaining the original session/agents.
	if _, err = s.db.Exec("DROP TABLE peer_messages; DROP TABLE access_requests; PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = s.Session(session.ID); err != nil {
		t.Fatal(err)
	}
	p := PeerMessage{ID: "message", Session: session.ID, Sender: a.ID, Recipient: b.ID, Body: "hello"}
	b.Mail = []string{"hello"}
	if err = s.QueuePeer(b, p, nil); err != nil {
		t.Fatal(err)
	}
	b.Mail = append(b.Mail, "must roll back")
	if err = s.QueuePeer(b, p, nil); err == nil {
		t.Fatal("duplicate audit ID accepted")
	}
	agents, err := s.Agents(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range agents {
		if agent.ID == b.ID && len(agent.Mail) != 1 {
			t.Fatal("failed transaction changed mailbox", agent.Mail)
		}
	}
	messages, err := s.PeerMessages(session.ID)
	if err != nil || len(messages) != 1 {
		t.Fatal(messages, err)
	}
}
