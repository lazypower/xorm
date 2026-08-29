// Copyright 2026 The Xorm Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package xorm

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/xorm/core"
	"xorm.io/xorm/dialects"
)

type transactionContextKey struct{}

type transactionRecorder struct {
	mu sync.Mutex

	beginContexts []context.Context
	beginOptions  []driver.TxOptions
	execContexts  []context.Context
	beginErr      error
	commits       int
	rollbacks     int
}

func (r *transactionRecorder) begin(ctx context.Context, opts driver.TxOptions) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.beginContexts = append(r.beginContexts, ctx)
	r.beginOptions = append(r.beginOptions, opts)
	return r.beginErr
}

func (r *transactionRecorder) exec(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.execContexts = append(r.execContexts, ctx)
}

func (r *transactionRecorder) committed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.commits++
}

func (r *transactionRecorder) rolledBack() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rollbacks++
}

func (r *transactionRecorder) counts() (commits, rollbacks int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commits, r.rollbacks
}

type transactionConnector struct {
	recorder *transactionRecorder
}

func (c *transactionConnector) Connect(context.Context) (driver.Conn, error) {
	return &transactionConn{recorder: c.recorder}, nil
}

func (c *transactionConnector) Driver() driver.Driver {
	return transactionDriver{recorder: c.recorder}
}

type transactionDriver struct {
	recorder *transactionRecorder
}

func (d transactionDriver) Open(string) (driver.Conn, error) {
	return &transactionConn{recorder: d.recorder}, nil
}

type transactionConn struct {
	recorder *transactionRecorder
}

func (c *transactionConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not implemented")
}

func (c *transactionConn) Close() error {
	return nil
}

func (c *transactionConn) Begin() (driver.Tx, error) {
	return nil, errors.New("BeginTx was not used")
}

func (c *transactionConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if err := c.recorder.begin(ctx, opts); err != nil {
		return nil, err
	}
	return &transactionTx{recorder: c.recorder}, nil
}

func (c *transactionConn) ExecContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	c.recorder.exec(ctx)
	return driver.RowsAffected(1), nil
}

type transactionTx struct {
	recorder *transactionRecorder
}

func (tx *transactionTx) Commit() error {
	tx.recorder.committed()
	return nil
}

func (tx *transactionTx) Rollback() error {
	tx.recorder.rolledBack()
	return nil
}

func newTransactionTestEngine(t *testing.T, recorder *transactionRecorder) *Engine {
	t.Helper()
	sqlDB := sql.OpenDB(&transactionConnector{recorder: recorder})
	dialect, err := dialects.OpenDialect("sqlite3", ":memory:")
	require.NoError(t, err)
	engine, err := NewEngineWithDialectAndDB("transaction-recorder", "", dialect, core.FromDB(sqlDB))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, engine.Close())
	})
	return engine
}

func TestSessionBeginTxForwardsContextAndOptions(t *testing.T) {
	recorder := new(transactionRecorder)
	engine := newTransactionTestEngine(t, recorder)
	ctx := context.WithValue(context.Background(), transactionContextKey{}, "transaction")
	session := engine.NewSession()
	t.Cleanup(func() {
		require.NoError(t, session.Close())
	})

	require.NoError(t, session.BeginTx(ctx, &sql.TxOptions{
		Isolation: sql.LevelSerializable,
		ReadOnly:  true,
	}))
	require.True(t, session.IsInTx())
	_, err := session.Exec("UPDATE transaction_test SET value = 1")
	require.NoError(t, err)
	require.NoError(t, session.Commit())

	require.Len(t, recorder.beginContexts, 1)
	assert.Equal(t, "transaction", recorder.beginContexts[0].Value(transactionContextKey{}))
	require.Len(t, recorder.beginOptions, 1)
	assert.Equal(t, driver.IsolationLevel(sql.LevelSerializable), recorder.beginOptions[0].Isolation)
	assert.True(t, recorder.beginOptions[0].ReadOnly)
	require.Len(t, recorder.execContexts, 1)
	assert.Equal(t, "transaction", recorder.execContexts[0].Value(transactionContextKey{}))
	assert.Equal(t, 1, recorder.commits)
	assert.Zero(t, recorder.rollbacks)
}

func TestSessionBeginTxForwardsEveryOption(t *testing.T) {
	isolationLevels := []sql.IsolationLevel{
		sql.LevelDefault,
		sql.LevelReadUncommitted,
		sql.LevelReadCommitted,
		sql.LevelWriteCommitted,
		sql.LevelRepeatableRead,
		sql.LevelSnapshot,
		sql.LevelSerializable,
		sql.LevelLinearizable,
	}
	for _, isolation := range isolationLevels {
		for _, readOnly := range []bool{false, true} {
			t.Run(isolation.String()+"/read-only="+strconv.FormatBool(readOnly), func(t *testing.T) {
				recorder := new(transactionRecorder)
				engine := newTransactionTestEngine(t, recorder)
				session := engine.NewSession()
				t.Cleanup(func() {
					require.NoError(t, session.Close())
				})

				require.NoError(t, session.BeginTx(context.Background(), &sql.TxOptions{
					Isolation: isolation,
					ReadOnly:  readOnly,
				}))
				require.NoError(t, session.Rollback())

				require.Len(t, recorder.beginOptions, 1)
				assert.Equal(t, driver.IsolationLevel(isolation), recorder.beginOptions[0].Isolation)
				assert.Equal(t, readOnly, recorder.beginOptions[0].ReadOnly)
			})
		}
	}
}

func TestSessionBeginUsesSessionContextAndDefaultOptions(t *testing.T) {
	recorder := new(transactionRecorder)
	engine := newTransactionTestEngine(t, recorder)
	ctx := context.WithValue(context.Background(), transactionContextKey{}, "session")
	session := engine.NewSession().Context(ctx)
	t.Cleanup(func() {
		require.NoError(t, session.Close())
	})

	originalContext := session.ctx
	require.NoError(t, session.Begin())
	require.NoError(t, session.Begin())
	require.NoError(t, session.Rollback())

	require.Len(t, recorder.beginContexts, 1)
	assert.Equal(t, "session", recorder.beginContexts[0].Value(transactionContextKey{}))
	require.Len(t, recorder.beginOptions, 1)
	assert.Zero(t, recorder.beginOptions[0])
	assert.Same(t, originalContext, session.ctx)
	assert.Zero(t, recorder.commits)
	assert.Equal(t, 1, recorder.rollbacks)
}

func TestSessionBeginTxFailurePreservesTransactionState(t *testing.T) {
	beginErr := errors.New("begin failed")
	recorder := &transactionRecorder{beginErr: beginErr}
	engine := newTransactionTestEngine(t, recorder)
	ctx := context.WithValue(context.Background(), transactionContextKey{}, "failed")
	originalContext := context.WithValue(context.Background(), transactionContextKey{}, "original")
	session := engine.NewSession().Context(originalContext)
	t.Cleanup(func() {
		require.NoError(t, session.Close())
	})

	err := session.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	require.ErrorIs(t, err, beginErr)
	assert.False(t, session.IsInTx())
	assert.Nil(t, session.tx)
	assert.Same(t, originalContext, session.ctx)
	assert.Zero(t, recorder.commits)
	assert.Zero(t, recorder.rollbacks)
}

func TestSessionBeginTxCanceledContextPreservesTransactionState(t *testing.T) {
	recorder := new(transactionRecorder)
	engine := newTransactionTestEngine(t, recorder)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	originalContext := context.WithValue(context.Background(), transactionContextKey{}, "original")
	session := engine.NewSession().Context(originalContext)
	t.Cleanup(func() {
		require.NoError(t, session.Close())
	})

	err := session.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, session.IsInTx())
	assert.Nil(t, session.tx)
	assert.Same(t, originalContext, session.ctx)
	assert.Empty(t, recorder.beginContexts)
}

func TestSessionBeginTxRejectsNilContext(t *testing.T) {
	recorder := new(transactionRecorder)
	engine := newTransactionTestEngine(t, recorder)
	originalContext := context.WithValue(context.Background(), transactionContextKey{}, "original")
	session := engine.NewSession().Context(originalContext)
	t.Cleanup(func() {
		require.NoError(t, session.Close())
	})

	err := session.BeginTx(nil, &sql.TxOptions{Isolation: sql.LevelSerializable})
	require.ErrorIs(t, err, ErrInvalidTransactionContext)
	assert.False(t, session.IsInTx())
	assert.Nil(t, session.tx)
	assert.Same(t, originalContext, session.ctx)
	assert.Empty(t, recorder.beginContexts)
}

func TestSessionBeginTxCancellationRollsBackDriverTransaction(t *testing.T) {
	recorder := new(transactionRecorder)
	engine := newTransactionTestEngine(t, recorder)
	ctx, cancel := context.WithCancel(context.Background())
	session := engine.NewSession()
	t.Cleanup(func() {
		require.NoError(t, session.Close())
	})

	require.NoError(t, session.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable}))
	cancel()
	require.Eventually(t, func() bool {
		_, rollbacks := recorder.counts()
		return rollbacks == 1
	}, time.Second, time.Millisecond)
	require.Error(t, session.Commit())
	assert.False(t, session.IsInTx())
	commits, rollbacks := recorder.counts()
	assert.Zero(t, commits)
	assert.Equal(t, 1, rollbacks)
}

func TestSessionBeginTxRejectsNestedTransaction(t *testing.T) {
	recorder := new(transactionRecorder)
	engine := newTransactionTestEngine(t, recorder)
	firstCtx := context.WithValue(context.Background(), transactionContextKey{}, "first")
	secondCtx := context.WithValue(context.Background(), transactionContextKey{}, "second")
	session := engine.NewSession()
	t.Cleanup(func() {
		require.NoError(t, session.Close())
	})

	require.NoError(t, session.BeginTx(firstCtx, &sql.TxOptions{Isolation: sql.LevelSerializable}))
	err := session.BeginTx(secondCtx, &sql.TxOptions{Isolation: sql.LevelReadUncommitted})
	require.ErrorIs(t, err, ErrTransactionAlreadyStarted)
	require.NoError(t, session.Rollback())

	require.Len(t, recorder.beginContexts, 1)
	assert.Equal(t, "first", recorder.beginContexts[0].Value(transactionContextKey{}))
	assert.Equal(t, "first", session.ctx.Value(transactionContextKey{}))
	require.Len(t, recorder.beginOptions, 1)
	assert.Equal(t, driver.IsolationLevel(sql.LevelSerializable), recorder.beginOptions[0].Isolation)
}

func TestSessionBeginTxStartsSubsequentTransaction(t *testing.T) {
	recorder := new(transactionRecorder)
	engine := newTransactionTestEngine(t, recorder)
	session := engine.NewSession()
	t.Cleanup(func() {
		require.NoError(t, session.Close())
	})

	require.NoError(t, session.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelSerializable}))
	require.NoError(t, session.Commit())
	require.NoError(t, session.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelReadCommitted}))
	require.NoError(t, session.Rollback())

	require.Len(t, recorder.beginOptions, 2)
	assert.Equal(t, driver.IsolationLevel(sql.LevelSerializable), recorder.beginOptions[0].Isolation)
	assert.Equal(t, driver.IsolationLevel(sql.LevelReadCommitted), recorder.beginOptions[1].Isolation)
	assert.Equal(t, 1, recorder.commits)
	assert.Equal(t, 1, recorder.rollbacks)
}

var (
	_ driver.Connector     = (*transactionConnector)(nil)
	_ driver.Driver        = transactionDriver{}
	_ driver.Conn          = (*transactionConn)(nil)
	_ driver.ConnBeginTx   = (*transactionConn)(nil)
	_ driver.ExecerContext = (*transactionConn)(nil)
	_ driver.Tx            = (*transactionTx)(nil)
)
