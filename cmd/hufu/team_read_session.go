package main

import (
	"context"

	"github.com/kjelly/hufu/internal/runtimestore"
)

type teamLoadReadSessionsKey struct{}

func withTeamLoadReadSessions(ctx context.Context, sessions *[]*runtimestore.ReadSession) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, teamLoadReadSessionsKey{}, sessions)
}

func attachTeamLoadReadSession(ctx context.Context, rs *runtimestore.ReadSession) bool {
	if ctx == nil || rs == nil {
		return false
	}
	sessions, ok := ctx.Value(teamLoadReadSessionsKey{}).(*[]*runtimestore.ReadSession)
	if !ok || sessions == nil {
		return false
	}
	*sessions = append(*sessions, rs)
	return true
}

func beginTeamLoadReadSession(ctx context.Context, workspace string) func() {
	rs, err := runtimestore.OpenReadSession(workspace)
	if err != nil || attachTeamLoadReadSession(ctx, rs) {
		return func() {}
	}
	return func() { _ = rs.Close() }
}
