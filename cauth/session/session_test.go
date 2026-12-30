package session_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/gocopper/copper/clogger"
	"github.com/gocopper/copper/csql"
	"github.com/gocopper/pkg/cauth"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

func TestValidateSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	defer db.Close()

	migration, err := cauth.SQLiteMigrations.ReadFile("migrations.sqlite.sql")
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(migration), "-- +migrate Down")
	_, err = db.ExecContext(ctx, up)
	require.NoError(t, err)

	queries := cauth.NewQueries(csql.NewQuerier(db, nil, csql.Config{Dialect: "sqlite3"}, clogger.NewNoop()))
	svc, err := cauth.NewSvc(queries, nil, cauth.Config{})
	require.NoError(t, err)
	hash, err := bcrypt.GenerateFromPassword([]byte("token"), bcrypt.MinCost)
	require.NoError(t, err)
	now := time.Now().In(time.FixedZone("UTC+5:30", 19800))
	for id, end := range map[string]time.Time{"active": now.Add(time.Minute), "expired": now.Add(-time.Minute)} {
		require.NoError(t, queries.InsertSession(ctx, &cauth.Session{
			UUID: id, UserUUID: "user", Token: hash, CreatedAt: now.Add(-time.Hour), UpdatedAt: now, ExpiresAt: end,
		}))
	}

	valid, _, err := svc.ValidateSession(ctx, "active", "token")
	require.NoError(t, err)
	require.True(t, valid)

	require.NoError(t, svc.Logout(ctx, "active"))
	for _, id := range []string{"active", "expired"} {
		valid, session, err := svc.ValidateSession(ctx, id, "token")
		require.NoError(t, err)
		require.False(t, valid, id)
		require.Nil(t, session)
	}
}
