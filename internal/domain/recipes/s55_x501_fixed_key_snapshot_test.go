package recipes

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// snapshotInterceptConnector 包装 SQLite 底层驱动，用于在只读查询间隙精准注入并发写入、
// 记录事务只读属性以及检查 SQL 是否误拼 FOR UPDATE。
type snapshotInterceptConnector struct {
	base         driver.Driver
	dsn          string
	mu           sync.Mutex
	beginTxOpts  []driver.TxOptions
	queries      []string
	afterQueryFn func(query string)
}

func (c *snapshotInterceptConnector) Driver() driver.Driver { return c.base }

func (c *snapshotInterceptConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &snapshotInterceptConn{Conn: conn, parent: c}, nil
}

type snapshotInterceptConn struct {
	driver.Conn
	parent *snapshotInterceptConnector
}

func (c *snapshotInterceptConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.parent.mu.Lock()
	c.parent.beginTxOpts = append(c.parent.beginTxOpts, opts)
	c.parent.mu.Unlock()
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

func (c *snapshotInterceptConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.parent.mu.Lock()
	c.parent.queries = append(c.parent.queries, query)
	cb := c.parent.afterQueryFn
	c.parent.mu.Unlock()
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err == nil && cb != nil {
		cb(query)
	}
	return rows, err
}

func (c *snapshotInterceptConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

// TestS55X501CheckModelKeyReadSnapshotAndNoPGForUpdate 验证 X5-01：
// 1) checkModelKey 在单笔只读快照事务中完成全部跨表查询，阻断并发首次部署 TOCTOU 误报「密钥已停用」；
// 2) PostgreSQL 方言下只读快照事务内绝不拼接 FOR UPDATE（防 25006 错误），仅写事务显式加行锁；
// 3) checkSharedKey 遇到普通密钥已升级为固定密钥或已删除时，不再以零值 enabled=0 误报「密钥已停用」；
// 4) 相邻预检路径 preflightReloadKey 同样使用只读快照事务且不拼接 FOR UPDATE。
func TestS55X501CheckModelKeyReadSnapshotAndNoPGForUpdate(t *testing.T) {
	t.Run("并发首次部署TOCTOU窗口下checkModelKey读快照不误报密钥已停用", func(t *testing.T) {
		svc, st := modelKeyFixture(t)
		ctx := t.Context()
		model := "MiniMaxAI/MiniMax-H3"

		var injected sync.Once
		var injectErr error
		connWrap := &snapshotInterceptConnector{
			base: st.Reader().Driver(),
			dsn:  st.DSN,
		}
		connWrap.afterQueryFn = func(query string) {
			if strings.Contains(query, "FROM gateway_keys") && strings.Contains(query, "fixed_model<>''") {
				injected.Do(func() {
					// 模拟协程 A 在协程 B 刚查完无固定密钥后，立即提交已启用固定密钥 K_A 与首条活跃部署。
					cred, _, err := svc.newModelCredential()
					if err != nil {
						injectErr = err
						return
					}
					now := core.UTCNowISO()
					tx, err := st.SQL.BeginTx(ctx, nil)
					if err != nil {
						injectErr = err
						return
					}
					defer tx.Rollback()
					if _, err = tx.ExecContext(ctx, `
INSERT INTO gateway_keys (id,name,key_hash,key_prefix,key_encrypted,scopes_json,allowed_models_json,rate_limit_rpm,enabled,created_at,fixed_mode,fixed_model)
VALUES (?, '并发首卡固定密钥', ?, ?, ?, '["videos"]', '["MiniMaxAI/MiniMax-H3"]', 120, 1, ?, 'simulation', ?)`,
						cred.id, cred.hash, cred.prefix, cred.encrypted, now, model); err != nil {
						injectErr = err
						return
					}
					if _, err = tx.ExecContext(ctx, `
INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,node_name,status,params_json,access_url,logs_json,model_name,gateway_base_url,gateway_endpoint_url,gateway_protocol,api_key_id,api_key_prefix,runtime_tuning_json,mode,created_at)
VALUES ('dep-peer-first','model-minimax-h3','MiniMax-H3','a','a','running','{}','http://127.0.0.1:8200','[]',?,'','','openai-video',?,?, '{}','simulation',?)`,
						model, cred.id, cred.prefix, now); err != nil {
						injectErr = err
						return
					}
					injectErr = tx.Commit()
				})
			}
		}
		roDB := sql.OpenDB(connWrap)
		defer roDB.Close()

		testStore := &db.Store{SQL: st.SQL, ReadSQL: roDB, Dialect: db.DialectSQLite, DSN: st.DSN}
		testSvc := cloneServiceWithStore(svc, testStore)

		if _, err := testSvc.checkModelKey(ctx, "simulation", model, "openai-video", true, "", nil); err != nil {
			t.Fatalf("并发首次部署窗口下 checkModelKey 不应误报失败，实际: %v", err)
		}
		if injectErr != nil {
			t.Fatalf("注入并发首次部署失败: %v", injectErr)
		}
		connWrap.mu.Lock()
		txCount := len(connWrap.beginTxOpts)
		readOnlyOK := txCount > 0 && connWrap.beginTxOpts[0].ReadOnly
		connWrap.mu.Unlock()
		if !readOnlyOK {
			t.Fatalf("checkModelKey 必须在只读事务快照内执行（期望 ReadOnly=true），实际事务数=%d", txCount)
		}
	})

	t.Run("PostgreSQL方言只读预检事务绝不拼接FOR_UPDATE", func(t *testing.T) {
		svc, st := modelKeyFixture(t)
		ctx := t.Context()
		nodeA := "a"
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-minimax-h3",
			NodeID:   &nodeA,
		}, "", "test")
		if err != nil {
			t.Fatalf("前置部署失败: %v", err)
		}

		connWrap := &snapshotInterceptConnector{
			base: st.Reader().Driver(),
			dsn:  st.DSN,
		}
		roDB := sql.OpenDB(connWrap)
		defer roDB.Close()

		// 构造模拟 PostgreSQL 方言但底层走拦截连接池的 Service，验证预检阶段绝不生成 FOR UPDATE。
		pgSvc := cloneServiceWithStore(svc, &db.Store{SQL: st.SQL, ReadSQL: roDB, Dialect: db.DialectPostgres, DSN: st.DSN})

		// SQLite 驱动本身不支持 sql.LevelRepeatableRead（仅 PG 支持），此处以只读查询器校验 PG SQL 不拼 FOR UPDATE，
		// 并直接断言 checkModelKey 在 PG 方言下请求了 ReadOnly+RepeatableRead 且下发 SQL 不含 FOR UPDATE。
		connWrap.mu.Lock()
		connWrap.queries = nil
		connWrap.beginTxOpts = nil
		connWrap.mu.Unlock()

		// 用支持忽略隔离级别的连接封装模拟 PostgreSQL BeginTx 接收 sql.LevelRepeatableRead。
		pgConnWrap := &pgSimReadOnlyConnector{snapshotInterceptConnector: connWrap}
		pgRODB := sql.OpenDB(pgConnWrap)
		defer pgRODB.Close()
		pgSvc.store = &db.Store{SQL: st.SQL, ReadSQL: pgRODB, Dialect: db.DialectPostgres, DSN: st.DSN}

		if _, err := pgSvc.checkModelKey(ctx, "simulation", dep.ModelName, dep.TuningProtocol, true, "", nil); err != nil {
			t.Fatalf("PostgreSQL 只读预检 checkModelKey 不应报错: %v", err)
		}
		if _, err := pgSvc.planReloadKey(ctx, pgSvc.store.Reader(), dep, derefString(dep.GatewayAccess.APIKeyID), dep.ModelName, false); err != nil {
			t.Fatalf("PostgreSQL 只读预检 planReloadKey 不应报错: %v", err)
		}

		connWrap.mu.Lock()
		defer connWrap.mu.Unlock()
		if len(connWrap.beginTxOpts) < 2 {
			t.Fatalf("预期 checkModelKey 与 planReloadKey 预检各开启 1 次只读快照事务，实际=%d", len(connWrap.beginTxOpts))
		}
		for i, opt := range connWrap.beginTxOpts {
			if !opt.ReadOnly || sql.IsolationLevel(opt.Isolation) != sql.LevelRepeatableRead {
				t.Errorf("第 %d 笔 PostgreSQL 预检事务期望 ReadOnly=true 且 RepeatableRead，实际 %+v", i+1, opt)
			}
		}
		for _, q := range connWrap.queries {
			if strings.Contains(strings.ToUpper(q), "FOR UPDATE") {
				t.Errorf("PostgreSQL 只读预检事务严禁拼接 FOR UPDATE（会触发 25006 错误），违规 SQL: %s", q)
			}
		}

		// 反向核对：PostgreSQL 写事务显式加锁开关 forUpdate=true 必须拼接 FOR UPDATE，forUpdate=false 绝不拼接。
		if c := readModelKeyClause(db.DialectPostgres, "", true); !strings.HasSuffix(c, " FOR UPDATE") {
			t.Errorf("PostgreSQL 写事务按模型查固定密钥应拼接 FOR UPDATE，实际: %q", c)
		}
		if c := readModelKeyClause(db.DialectPostgres, "gwk-1", true); !strings.HasSuffix(c, " FOR UPDATE") {
			t.Errorf("PostgreSQL 写事务按编号查密钥应拼接 FOR UPDATE，实际: %q", c)
		}
		if c := readModelKeyClause(db.DialectPostgres, "", false); strings.Contains(c, "FOR UPDATE") {
			t.Errorf("PostgreSQL 只读查询按模型查固定密钥不得拼接 FOR UPDATE，实际: %q", c)
		}
		if q := modelMembersQuery(db.DialectPostgres, true); !strings.HasSuffix(q, " FOR UPDATE") {
			t.Errorf("PostgreSQL 写事务查活跃成员应拼接 FOR UPDATE，实际: %q", q)
		}
		if q := modelMembersQuery(db.DialectPostgres, false); strings.Contains(q, "FOR UPDATE") {
			t.Errorf("PostgreSQL 只读查询查活跃成员不得拼接 FOR UPDATE，实际: %q", q)
		}
	})

	t.Run("checkSharedKey遇到已升级固定密钥或已删除密钥时不误报密钥已停用", func(t *testing.T) {
		svc, st := modelKeyFixture(t)
		ctx := t.Context()
		dep, err := svc.DeployRecipe(ctx, modelKeyRequest("a"), "", "test")
		if err != nil {
			t.Fatalf("部署固定密钥模型失败: %v", err)
		}
		keyID := derefString(dep.GatewayAccess.APIKeyID)
		member := modelMember{id: dep.ID, key: keyID, protocol: dep.TuningProtocol}

		// 1. 密钥已升级为当前模型的有效固定密钥：不应报「密钥已停用」
		got, err := svc.checkSharedKey(ctx, st.Reader(), "simulation", dep.ModelName, []modelMember{member}, member, dep.TuningProtocol)
		if err != nil {
			t.Fatalf("密钥已升级为当前模型启用固定密钥时不应误报错误，实际: %v", err)
		}
		if got.id != keyID {
			t.Fatalf("期望返回该固定密钥 %q，实际 %q", keyID, got.id)
		}

		// 2. 密钥行已不存在（被并发删除）：应报状态变化冲突，绝不能误报「密钥已停用」
		missing := modelMember{id: dep.ID, key: "gwk-deleted-missing", protocol: dep.TuningProtocol}
		_, err = svc.checkSharedKey(ctx, st.Reader(), "simulation", dep.ModelName, []modelMember{missing}, missing, dep.TuningProtocol)
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("缺失密钥应返回 ErrConflict，实际: %v", err)
		}
		if strings.Contains(err.Error(), "密钥已停用") {
			t.Fatalf("缺失密钥绝不能落入零值误报「密钥已停用」，实际: %v", err)
		}
	})

	t.Run("preflightReloadKey预检读快照阻断中途固定升级导致的误冲突", func(t *testing.T) {
		svc, st := modelKeyFixture(t)
		ctx := t.Context()
		nodeA := "a"
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-minimax-h3",
			NodeID:   &nodeA,
		}, "", "test")
		if err != nil {
			t.Fatalf("前置部署失败: %v", err)
		}
		keyID := derefString(dep.GatewayAccess.APIKeyID)

		var upgraded sync.Once
		var upgradeErr error
		connWrap := &snapshotInterceptConnector{
			base: st.Reader().Driver(),
			dsn:  st.DSN,
		}
		connWrap.afterQueryFn = func(query string) {
			if strings.Contains(query, "FROM gateway_keys") && strings.Contains(query, "fixed_model<>''") {
				upgraded.Do(func() {
					_, upgradeErr = st.SQL.ExecContext(ctx, `UPDATE gateway_keys SET fixed_mode='simulation', fixed_model=? WHERE id=?`, dep.ModelName, keyID)
				})
			}
		}
		roDB := sql.OpenDB(connWrap)
		defer roDB.Close()

		testSvc := cloneServiceWithStore(svc, &db.Store{SQL: st.SQL, ReadSQL: roDB, Dialect: db.DialectSQLite, DSN: st.DSN})

		if _, err := testSvc.planReloadKey(ctx, testSvc.store.Reader(), dep, keyID, dep.ModelName, false); err != nil {
			t.Fatalf("重载预检读快照内不应因中途固定升级而误冲突，实际: %v", err)
		}
		if upgradeErr != nil {
			t.Fatalf("模拟并发升级固定密钥失败: %v", upgradeErr)
		}
	})
}

// cloneServiceWithStore 复制 Service 非锁字段并替换底层存储，避免按值拷贝 sync.Mutex 触发 go vet 告警。
func cloneServiceWithStore(svc *Service, st *db.Store) *Service {
	return &Service{
		store:             st,
		settings:          svc.settings,
		vault:             svc.vault,
		cat:               svc.cat,
		nodeLocks:         svc.nodeLocks,
		executor:          svc.executor,
		onCatalogChanged:  svc.onCatalogChanged,
		hasActiveTraining: svc.hasActiveTraining,
		onNodeReset:       svc.onNodeReset,
		nowFunc:           svc.nowFunc,
		probeFails:        make(map[string]int),
		nodeEpochs:        make(map[string]uint64),
		hubClient:         svc.hubClient,
		hubBaseURL:        svc.hubBaseURL,
		hubMirrorURL:      svc.hubMirrorURL,
	}
}

// pgSimReadOnlyConnector 模拟 PostgreSQL 接受 RepeatableRead 隔离级别并透传至 SQLite 连接执行。
type pgSimReadOnlyConnector struct {
	*snapshotInterceptConnector
}

func (c *pgSimReadOnlyConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.snapshotInterceptConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &pgSimReadOnlyConn{snapshotInterceptConn: conn.(*snapshotInterceptConn)}, nil
}

type pgSimReadOnlyConn struct {
	*snapshotInterceptConn
}

func (c *pgSimReadOnlyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.parent.mu.Lock()
	c.parent.beginTxOpts = append(c.parent.beginTxOpts, opts)
	c.parent.mu.Unlock()
	// 底层是 SQLite，记录原始 opts（含 RepeatableRead）后按 SQLite 支持的只读选项开启事务。
	sqliteOpts := driver.TxOptions{ReadOnly: opts.ReadOnly}
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, sqliteOpts)
	}
	return c.Conn.Begin()
}
