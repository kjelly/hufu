package team

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The index is only a pointer to the last transition in each scope. Verify
// both directions so deleting a refusal cannot turn it into a cache miss.
func (h authorizationHistory) verify(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT scope,event_id,event_hash FROM task_authorizations")
	if err != nil {
		return fmt.Errorf("read task authorization index: %w", err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var scope, id, hash string
		if err := rows.Scan(&scope, &id, &hash); err != nil {
			return fmt.Errorf("decode task authorization index: %w", err)
		}
		head, ok := h.heads[scope]
		if !ok || head.eventID != id || head.hash != hash {
			return ErrTaskAuthorizationIndex
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read task authorization index: %w", err)
	}
	if count != len(h.heads) {
		return ErrTaskAuthorizationIndex
	}
	return nil
}

func (a authorizationHead) persist(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO task_authorizations(scope,event_id,event_hash) VALUES(?,?,?)
 ON CONFLICT(scope) DO UPDATE SET event_id=excluded.event_id,event_hash=excluded.event_hash`, a.Scope, a.eventID, a.hash)
	if err != nil {
		return fmt.Errorf("write task authorization index: %w", err)
	}
	return nil
}

// The caller holds the immediate write transaction and has synchronized
// the verified prefix. The new event timestamp was assigned under that lock.
func indexTaskAuthorization(ctx context.Context, tx *sql.Tx, prefix []RunEvent, event RunEvent) error {
	h, err := replayTaskAuthorizations(prefix)
	if err != nil {
		return err
	}
	if err := h.verify(ctx, tx); err != nil {
		return err
	}
	head, err := h.apply(event)
	if err != nil {
		return err
	}
	return head.persist(ctx, tx)
}

// LookupTaskAuthorization reports a live decision or the zero action for
// an unrelated or inactive scope. An approval still requires atomic spend.
func (es *EventStore) LookupTaskAuthorization(ctx context.Context, target TaskAuthorizationTarget) (TaskAuthorizationAction, error) {
	scope, err := es.authorizationScope(target)
	if err != nil {
		return "", err
	}
	var action TaskAuthorizationAction
	err = es.withTaskAuthorizationHistory(ctx, func(tx *sql.Tx, h authorizationHistory) error {
		if err := h.verify(ctx, tx); err != nil {
			return err
		}
		if head := h.heads[scope]; head.active(time.Now()) {
			action = head.Action
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return action, nil
}

// RebuildTaskAuthorizationIndex explicitly repairs the derived projection
// only after the complete event chain and its transitions validate.
func (es *EventStore) RebuildTaskAuthorizationIndex(ctx context.Context) error {
	if es.readOnly {
		return errors.New("event store is read-only")
	}
	return es.withTaskAuthorizationHistory(ctx, func(tx *sql.Tx, h authorizationHistory) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM task_authorizations"); err != nil {
			return fmt.Errorf("clear task authorization index: %w", err)
		}
		for _, head := range h.heads {
			if err := head.persist(ctx, tx); err != nil {
				return err
			}
		}
		return nil
	})
}

func (es *EventStore) withTaskAuthorizationHistory(ctx context.Context, fn func(*sql.Tx, authorizationHistory) error) error {
	if err := es.acquire(ctx); err != nil {
		return err
	}
	defer es.release()
	if es.closed || es.store == nil {
		return errors.New("event store unavailable")
	}
	if err := es.store.CheckCurrent(); err != nil {
		return err
	}
	tx, err := es.store.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin task authorization read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	state, err := loadFullState(ctx, tx, "", "")
	if err != nil {
		return err
	}
	if err := fn(tx, state.authorizations); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit task authorization index: %w", err)
	}
	return nil
}
