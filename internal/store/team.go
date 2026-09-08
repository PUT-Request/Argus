package store

import (
	"encoding/json"
	"fmt"
)

type PeerMessage struct{ ID, Session, Sender, Recipient, Kind, Body, RequestID, Created string }
type AccessRequest struct {
	ID         string `json:"id"`
	Session    string `json:"session"`
	Requester  string `json:"requester"`
	Owner      string `json:"owner"`
	Path       string `json:"path"`
	Permission string `json:"permission"`
	Status     string `json:"status"`
	Reason     string `json:"reason"`
	Response   string `json:"response,omitempty"`
	Created    string `json:"created"`
}

// QueuePeer commits the audit record, recipient mailbox, and optional access
// decision together so resume never loses a successfully accepted message.
func (s *Store) QueuePeer(target Agent, p PeerMessage, request *AccessRequest) error {
	state, err := json.Marshal(target)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.Exec("UPDATE agents SET state=? WHERE id=? AND session_id=?", state, target.ID, p.Session)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 || target.ID != p.Recipient {
		return fmt.Errorf("unknown message recipient")
	}
	if _, err = tx.Exec("INSERT INTO peer_messages VALUES(?,?,?,?,?,?,?,?)", p.ID, p.Session, p.Sender, p.Recipient, p.Kind, p.Body, p.RequestID, p.Created); err != nil {
		return err
	}
	if request != nil {
		if request.Session != p.Session {
			return fmt.Errorf("request belongs to another session")
		}
		b, err := json.Marshal(request)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO access_requests VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET state=excluded.state", request.ID, request.Session, b); err != nil {
			return err
		}
	}
	return tx.Commit()
}
func (s *Store) AccessRequest(session, id string) (AccessRequest, error) {
	var b []byte
	var r AccessRequest
	err := s.db.QueryRow("SELECT state FROM access_requests WHERE session_id=? AND id=?", session, id).Scan(&b)
	if err != nil {
		return r, err
	}
	err = json.Unmarshal(b, &r)
	return r, err
}
func (s *Store) AccessRequests(session string) ([]AccessRequest, error) {
	rows, err := s.db.Query("SELECT state FROM access_requests WHERE session_id=? ORDER BY rowid", session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccessRequest
	for rows.Next() {
		var b []byte
		var r AccessRequest
		if err = rows.Scan(&b); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(b, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *Store) PeerMessages(session string) ([]PeerMessage, error) {
	rows, err := s.db.Query("SELECT id,session_id,sender,recipient,kind,body,request_id,created FROM peer_messages WHERE session_id=? ORDER BY rowid", session)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PeerMessage
	for rows.Next() {
		var p PeerMessage
		if err = rows.Scan(&p.ID, &p.Session, &p.Sender, &p.Recipient, &p.Kind, &p.Body, &p.RequestID, &p.Created); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
