package model

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/yaoapp/kun/exception"
	"github.com/yaoapp/kun/log"
	"github.com/yaoapp/xun/capsule"
	"github.com/yaoapp/xun/dbal/query"
)

const (
	// DefaultTxConnector 默认主库数据源标识
	DefaultTxConnector = "default"

	// DefaultTransactionTimeout 物理事务默认超时上限，防止未设置 deadline 的后台任务长期挂锁
	DefaultTransactionTimeout = 30 * time.Second
)

// TxContextKey context key for transaction session
type txContextKey struct{}

// TxContextKeyInstance transaction context key instance
var TxContextKeyInstance = txContextKey{}

// TransactionOption 物理事务配置项
type TransactionOption struct {
	// Timeout 事务超时时长：0 表示使用 DefaultTransactionTimeout(30s)；小于 0 表示不额外附加超时
	Timeout time.Duration
	// Connector 数据源/引擎名称，空字符串默认归属 "default"
	Connector string
	// Query 该数据源对应的 xun Query 实例，为空且 Connector=="default" 时使用 capsule.Query()
	Query query.Query
}

// TxSession represents an active, physical transaction session
type TxSession struct {
	Tx        *sqlx.Tx
	Query     query.Query
	Connector string
	Driver    string
	closed    atomic.Bool
	spSeq     atomic.Uint64
	mu        sync.Mutex
}

func normalizeTxConnector(connector string) string {
	trimmed := strings.ToLower(strings.TrimSpace(connector))
	if trimmed == "" {
		return DefaultTxConnector
	}
	return trimmed
}

func isOracleLikeDriver(driver string) bool {
	d := strings.ToLower(strings.TrimSpace(driver))
	return d == "dm" || d == "dameng" || d == "oracle" || strings.Contains(d, "dm")
}

// IsClosed 以并发安全的方式判断事务会话是否已关闭
func (sess *TxSession) IsClosed() bool {
	if sess == nil {
		return true
	}
	return sess.closed.Load()
}

// BeginTx starts a physical database transaction on default connector
func BeginTx(ctx ...context.Context) (*TxSession, error) {
	return BeginTxWithOption(TransactionOption{}, ctx...)
}

// BeginTxWithOption starts a physical database transaction on the specified connector/query
func BeginTxWithOption(opt TransactionOption, ctx ...context.Context) (*TxSession, error) {
	connector := normalizeTxConnector(opt.Connector)
	qb := opt.Query
	if qb == nil {
		if connector != DefaultTxConnector {
			return nil, fmt.Errorf("database query builder not available for connector %q", connector)
		}
		if capsule.Global == nil {
			return nil, fmt.Errorf("database connection not initialized")
		}
		qb = capsule.Query()
	}

	db := qb.DB(true)
	if db == nil {
		return nil, fmt.Errorf("database write connection not available")
	}

	driverName, _ := qb.Driver()

	var tx *sqlx.Tx
	var err error
	if len(ctx) > 0 && ctx[0] != nil {
		tx, err = db.BeginTxx(ctx[0], nil)
	} else {
		tx, err = db.Beginx()
	}
	if err != nil {
		return nil, err
	}

	return &TxSession{
		Tx:        tx,
		Query:     qb.WithTx(tx),
		Connector: connector,
		Driver:    driverName,
	}, nil
}

// Commit commits the active transaction
func (sess *TxSession) Commit() error {
	if sess == nil {
		return nil
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.closed.Load() {
		return nil
	}
	sess.closed.Store(true)
	if sess.Tx == nil {
		return nil
	}
	return sess.Tx.Commit()
}

// Rollback rolls back the active transaction
func (sess *TxSession) Rollback() error {
	if sess == nil {
		return nil
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if sess.closed.Load() {
		return nil
	}
	sess.closed.Store(true)
	if sess.Tx == nil {
		return nil
	}
	return sess.Tx.Rollback()
}

// WithTxContext injects a transaction session into context
func WithTxContext(ctx context.Context, sess *TxSession) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, TxContextKeyInstance, sess)
}

// WithoutTx strips any active transaction session from context while preserving cancellation/values.
// Must be used when launching async jobs or timers so background goroutines never share a parent *sqlx.Tx.
func WithoutTx(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithValue(ctx, TxContextKeyInstance, (*TxSession)(nil))
}

// TxFromContext extracts active transaction session from context
func TxFromContext(ctx context.Context) (*TxSession, bool) {
	if ctx == nil {
		return nil, false
	}
	sess, ok := ctx.Value(TxContextKeyInstance).(*TxSession)
	return sess, ok && sess != nil && !sess.closed.Load()
}

// TxForConnector extracts an active transaction session only when its connector matches.
// Prevents leaking a default-DB transaction into external/heterogeneous database connectors.
func TxForConnector(ctx context.Context, connector string) (*TxSession, bool) {
	sess, ok := TxFromContext(ctx)
	if !ok {
		return nil, false
	}
	if normalizeTxConnector(sess.Connector) != normalizeTxConnector(connector) {
		return nil, false
	}
	return sess, true
}

// Transaction executes a function within a physical database transaction on default connector.
// Supports re-entrant nesting via SAVEPOINT on the same physical connection.
func Transaction(fn func(ctx context.Context) error, ctxs ...context.Context) error {
	return TransactionWithOption(fn, TransactionOption{}, ctxs...)
}

// TransactionWithOption executes a function within a physical database transaction with options.
// - Top-level entry: starts *sqlx.Tx with timeout guard (default 30s), commits on nil error, rolls back on error/panic.
// - Nested re-entry on same connector: reuses parent *sqlx.Tx via SAVEPOINT without borrowing a second connection.
func TransactionWithOption(fn func(ctx context.Context) error, opt TransactionOption, ctxs ...context.Context) (err error) {
	var parentCtx context.Context = context.Background()
	if len(ctxs) > 0 && ctxs[0] != nil {
		parentCtx = ctxs[0]
	}

	connector := normalizeTxConnector(opt.Connector)

	// 嵌套重入：同数据源复用父物理事务，通过 SAVEPOINT 实现真嵌套与局部回滚
	if parentSess, ok := TxForConnector(parentCtx, connector); ok {
		return runNestedSavepoint(parentCtx, parentSess, opt, fn)
	}

	txParentCtx := parentCtx
	var cancel context.CancelFunc
	timeout := opt.Timeout
	if timeout == 0 {
		timeout = DefaultTransactionTimeout
	}
	if timeout > 0 {
		txParentCtx, cancel = context.WithTimeout(parentCtx, timeout)
		defer cancel()
	}

	sess, err := BeginTxWithOption(opt, txParentCtx)
	if err != nil {
		log.Error("[Model.Transaction] BeginTx failed (connector=%s): %v", connector, err)
		return err
	}

	txCtx := WithTxContext(txParentCtx, sess)

	defer func() {
		if r := recover(); r != nil {
			_ = sess.Rollback()
			err = exception.Catch(r)
			if err != nil {
				exception.DebugPrint(err, "Transaction Panic Rollback")
			}
		} else if err != nil {
			_ = sess.Rollback()
		} else {
			commitErr := sess.Commit()
			if commitErr != nil {
				err = commitErr
			}
		}
	}()

	err = fn(txCtx)
	return err
}

func runNestedSavepoint(parentCtx context.Context, sess *TxSession, opt TransactionOption, fn func(ctx context.Context) error) (err error) {
	if sess.Tx == nil {
		return fmt.Errorf("[Model.Transaction] nested transaction cannot run on nil sqlx.Tx")
	}

	nestedCtx := parentCtx
	var cancel context.CancelFunc
	if opt.Timeout > 0 {
		nestedCtx, cancel = context.WithTimeout(parentCtx, opt.Timeout)
		defer cancel()
	}

	spName := fmt.Sprintf("yao_sp_%d", sess.spSeq.Add(1))
	if _, spErr := sess.Tx.ExecContext(nestedCtx, "SAVEPOINT "+spName); spErr != nil {
		return fmt.Errorf("[Model.Transaction] create savepoint %s failed: %w", spName, spErr)
	}

	oracleLike := isOracleLikeDriver(sess.Driver)

	defer func() {
		if r := recover(); r != nil {
			err = exception.Catch(r)
			if err != nil {
				exception.DebugPrint(err, "Nested Transaction Savepoint Panic Rollback")
			}
		}

		if err != nil {
			rbCtx := nestedCtx
			if rbCtx.Err() != nil {
				rbCtx = context.Background()
			}
			rbSQL := "ROLLBACK TO SAVEPOINT " + spName
			if oracleLike {
				rbSQL = "ROLLBACK TO " + spName
			}
			if _, rbErr := sess.Tx.ExecContext(rbCtx, rbSQL); rbErr != nil {
				log.Error("[Model.Transaction] rollback savepoint %s failed: %v", spName, rbErr)
			}
			if !oracleLike {
				_, _ = sess.Tx.ExecContext(rbCtx, "RELEASE SAVEPOINT "+spName)
			}
			return
		}

		if !oracleLike {
			if _, relErr := sess.Tx.ExecContext(nestedCtx, "RELEASE SAVEPOINT "+spName); relErr != nil {
				err = fmt.Errorf("[Model.Transaction] release savepoint %s failed: %w", spName, relErr)
			}
		}
	}()

	err = fn(nestedCtx)
	return err
}

// Query returns the query builder for this model (supports transaction seam)
func (mod *Model) Query(ctx ...context.Context) query.Query {
	if len(ctx) > 0 && ctx[0] != nil {
		if sess, ok := TxForConnector(ctx[0], DefaultTxConnector); ok {
			if sess.Query == nil {
				exception.New("[Model.Query] active transaction session has nil query", 500).Throw()
			}
			return sess.Query.WithContext(ctx[0])
		}
		if capsule.Global != nil {
			return capsule.Query().WithContext(ctx[0])
		}
	}
	return capsule.Query()
}
