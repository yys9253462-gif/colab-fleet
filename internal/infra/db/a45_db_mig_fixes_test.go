// 本文件针对审计 #1656 全部 6 项数据库与迁移缺陷提供端到端红变绿真实行为测试。
package db

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pressly/goose/v3"
)

// mockPGHandshakeServer 为轻量级内存 PostgreSQL v3 握手服务端，用于真实驱动 pgx/v5 端到端行为测试。
type mockPGHandshakeServer struct {
	ln           net.Listener
	mu           sync.Mutex
	startupPairs []map[string]string
	queries      []string
}

func startMockPGHandshakeServer(t *testing.T) *mockPGHandshakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("启动内存模拟 PG 监听失败: %v", err)
	}
	srv := &mockPGHandshakeServer{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.handleConn(conn)
		}
	}()
	return srv
}

func (s *mockPGHandshakeServer) Addr() string {
	return s.ln.Addr().String()
}

func (s *mockPGHandshakeServer) handleConn(conn net.Conn) {
	defer conn.Close()
	rd := bufio.NewReader(conn)

	// 读取 StartupMessage（先处理可能出现的 SSLRequest 80877103）。
	var params map[string]string
	for {
		var msgLen int32
		if err := binary.Read(rd, binary.BigEndian, &msgLen); err != nil || msgLen < 8 || msgLen > 65536 {
			return
		}
		body := make([]byte, msgLen-4)
		if _, err := io.ReadFull(rd, body); err != nil {
			return
		}
		code := binary.BigEndian.Uint32(body[:4])
		if code == 80877103 { // SSLRequest
			_, _ = conn.Write([]byte{'N'})
			continue
		}
		if code != 196608 { // protocol 3.0
			return
		}
		params = make(map[string]string)
		parts := bytes.Split(body[4:], []byte{0})
		for i := 0; i+1 < len(parts); i += 2 {
			k := string(parts[i])
			if k == "" {
				break
			}
			params[k] = string(parts[i+1])
		}
		break
	}

	s.mu.Lock()
	s.startupPairs = append(s.startupPairs, params)
	s.mu.Unlock()

	// 计算本次会话在真实 PG 下最终生效的 transaction_read_only（options 中后出现的 -c 参数可覆盖单独 Startup 参数）。
	readOnly := strings.EqualFold(params["default_transaction_read_only"], "on")
	if optsStr := strings.ToLower(params["options"]); strings.Contains(optsStr, "default_transaction_read_only=off") ||
		strings.Contains(optsStr, "default-transaction-read-only=off") ||
		strings.Contains(optsStr, "default_transaction_read_only=false") {
		readOnly = false
	}

	// 发送 AuthenticationOk + ParameterStatus + ReadyForQuery。
	var authOK [9]byte
	authOK[0] = 'R'
	binary.BigEndian.PutUint32(authOK[1:5], 8)
	binary.BigEndian.PutUint32(authOK[5:9], 0)
	if _, err := conn.Write(authOK[:]); err != nil {
		return
	}
	writePGMsg(conn, 'S', append([]byte("server_version\x00"), []byte("16.0\x00")...))
	writePGMsg(conn, 'Z', []byte{'I'})

	for {
		msgType, err := rd.ReadByte()
		if err != nil {
			return
		}
		var mLen int32
		if err := binary.Read(rd, binary.BigEndian, &mLen); err != nil || mLen < 4 || mLen > 1<<20 {
			return
		}
		payload := make([]byte, mLen-4)
		if _, err := io.ReadFull(rd, payload); err != nil {
			return
		}
		switch msgType {
		case 'X': // Terminate
			return
		case 'Q': // SimpleQuery
			q := strings.TrimSpace(strings.TrimRight(string(payload), "\x00"))
			s.mu.Lock()
			s.queries = append(s.queries, q)
			s.mu.Unlock()
			low := strings.ToLower(q)
			switch {
			case q == "" || q == ";":
				writePGMsg(conn, 'I', nil)
			case strings.Contains(low, "show transaction_read_only"):
				val := "off"
				if readOnly {
					val = "on"
				}
				writePGSingleTextRow(conn, "transaction_read_only", val, "SHOW")
			case strings.Contains(low, "pg_is_in_recovery"):
				writePGSingleTextRow(conn, "pg_is_in_recovery", "f", "SELECT 1")
			default:
				writePGMsg(conn, 'C', []byte("SELECT 0\x00"))
			}
			writePGMsg(conn, 'Z', []byte{'I'})
		case 'S': // Sync
			writePGMsg(conn, 'Z', []byte{'I'})
		}
	}
}

func writePGMsg(w io.Writer, typ byte, payload []byte) {
	var hdr [5]byte
	hdr[0] = typ
	binary.BigEndian.PutUint32(hdr[1:5], uint32(len(payload)+4))
	_, _ = w.Write(hdr[:])
	if len(payload) > 0 {
		_, _ = w.Write(payload)
	}
}

func writePGSingleTextRow(w io.Writer, colName, val, tag string) {
	// RowDescription ('T')
	var rd bytes.Buffer
	_ = binary.Write(&rd, binary.BigEndian, int16(1))
	rd.WriteString(colName)
	rd.WriteByte(0)
	_ = binary.Write(&rd, binary.BigEndian, int32(0))  // table OID
	_ = binary.Write(&rd, binary.BigEndian, int16(0))  // attr num
	_ = binary.Write(&rd, binary.BigEndian, int32(25)) // TEXT OID
	_ = binary.Write(&rd, binary.BigEndian, int16(-1)) // typlen
	_ = binary.Write(&rd, binary.BigEndian, int32(-1)) // typmod
	_ = binary.Write(&rd, binary.BigEndian, int16(0))  // text format
	writePGMsg(w, 'T', rd.Bytes())

	// DataRow ('D')
	var dr bytes.Buffer
	_ = binary.Write(&dr, binary.BigEndian, int16(1))
	_ = binary.Write(&dr, binary.BigEndian, int32(len(val)))
	dr.WriteString(val)
	writePGMsg(w, 'D', dr.Bytes())

	// CommandComplete ('C')
	writePGMsg(w, 'C', append([]byte(tag), 0))
}

// TestA45PostgresReadOnlyTargetSessionAttrsAndOptionsGuard 验证 #1656-1 [P1]：
// 1）只读模式打开带 target_session_attrs=read-write 的高可用连接串时，须降级为 primary 校验并成功连通；
// 2）只读模式下连接串 options 携带 -c default_transaction_read_only=off 等覆盖项时必须被剥离防绕过。
func TestA45PostgresReadOnlyTargetSessionAttrsAndOptionsGuard(t *testing.T) {
	t.Run("纯只读加 target_session_attrs=read-write 必须降级为 primary 校验并连通", func(t *testing.T) {
		srv := startMockPGHandshakeServer(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		dsn := "postgresql://nexus:FAKE-HA-PASS@" + srv.Addr() + "/colab?sslmode=disable&target_session_attrs=read-write"
		store, err := OpenPostgresWithOptions(ctx, dsn, PostgresPoolOptions{
			SkipMigrate:  true,
			ReadOnly:     true,
			MaxOpenConns: 1,
			MaxIdleConns: 1,
		})
		if err != nil {
			t.Fatalf("只读模式连接带 target_session_attrs=read-write 的主库应降级为 primary 校验并成功，实际失败: %v", err)
		}
		defer store.Close()

		srv.mu.Lock()
		defer srv.mu.Unlock()
		if len(srv.startupPairs) == 0 || srv.startupPairs[0]["default_transaction_read_only"] != "on" {
			t.Fatalf("只读模式必须下发 default_transaction_read_only=on: %+v", srv.startupPairs)
		}
		sawPrimary := false
		for _, q := range srv.queries {
			if strings.Contains(strings.ToLower(q), "pg_is_in_recovery") {
				sawPrimary = true
			}
			if strings.Contains(strings.ToLower(q), "show transaction_read_only") {
				t.Fatalf("只读模式不应发送 show transaction_read_only: %v", srv.queries)
			}
		}
		if !sawPrimary {
			t.Fatalf("未观察到降级后的 pg_is_in_recovery 主库探测: %v", srv.queries)
		}
	})

	t.Run("只读模式剥离 options 中关闭只读的覆写并保留其他合法选项", func(t *testing.T) {
		srv := startMockPGHandshakeServer(t)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		dsn := "postgresql://nexus:FAKE-HA-PASS@" + srv.Addr() + "/colab?sslmode=disable&target_session_attrs=read-write&options=-c%20search_path%3Dapp%20-c%20default_transaction_read_only%3Doff%20-cdefault_transaction_read_only%3D0%20--default-transaction-read-only%3Dfalse"
		store, err := OpenPostgresWithOptions(ctx, dsn, PostgresPoolOptions{
			SkipMigrate:  true,
			ReadOnly:     true,
			MaxOpenConns: 1,
			MaxIdleConns: 1,
		})
		if err != nil {
			t.Fatalf("带 options 的只读高可用连接应安全剥离覆写并连通，实际失败: %v", err)
		}
		defer store.Close()

		srv.mu.Lock()
		defer srv.mu.Unlock()
		if len(srv.startupPairs) == 0 {
			t.Fatal("未收到模拟 PG 握手参数")
		}
		params := srv.startupPairs[0]
		if params["default_transaction_read_only"] != "on" {
			t.Fatalf("只读模式必须下发 default_transaction_read_only=on，实际 %q", params["default_transaction_read_only"])
		}
		optsLow := strings.ToLower(params["options"])
		if strings.Contains(optsLow, "default_transaction_read_only") || strings.Contains(optsLow, "default-transaction-read-only") {
			t.Fatalf("只读模式未剥离 options 中的只读关闭覆写参数: %q", params["options"])
		}
		if !strings.Contains(params["options"], "search_path=app") {
			t.Fatalf("剥离冲突选项时不应误删合法的 search_path 选项，实际 options=%q", params["options"])
		}
	})
}

// TestA45PostgresMixedCaseSchemeNormalizedForDriver 验证 #1656-2 [P1]：
// 大写或混合大小写协议头经 ValidatePostgresDSN 后必须归一化为小写，驱动 pgx.ParseConfig 与 OpenPostgresWithOptions 均正常解析。
func TestA45PostgresMixedCaseSchemeNormalizedForDriver(t *testing.T) {
	srv := startMockPGHandshakeServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	for _, raw := range []string{
		"POSTGRESQL://nexus:FAKE-CASE-PASS@" + srv.Addr() + "/colab?sslmode=disable",
		"Postgres://nexus:FAKE-CASE-PASS@" + srv.Addr() + "/colab?sslmode=disable",
	} {
		clean, err := ValidatePostgresDSN(raw)
		if err != nil {
			t.Fatalf("ValidatePostgresDSN 应放行大小写协议头 %q: %v", raw, err)
		}
		if !strings.HasPrefix(clean, "postgres://") && !strings.HasPrefix(clean, "postgresql://") {
			t.Fatalf("ValidatePostgresDSN 未将协议头归一化为小写: got=%q", clean)
		}
		if _, err := pgx.ParseConfig(clean); err != nil {
			t.Fatalf("归一化后的 DSN 仍无法被 pgx.ParseConfig 解析: %v", err)
		}
		st, err := OpenPostgresWithOptions(ctx, raw, PostgresPoolOptions{
			SkipMigrate:  true,
			MaxOpenConns: 1,
			MaxIdleConns: 1,
		})
		if err != nil {
			t.Fatalf("OpenPostgresWithOptions 连接混合大小写协议头失败: %v", err)
		}
		_ = st.Close()
	}
}

// TestA45MaskLibpqSSLPasswordAndEscapedSemicolon 验证 #1656-3 [P1]：
// MaskDSN 必须覆盖 sslpassword、无引号反斜杠转义空格与分号防截断。
func TestA45MaskLibpqSSLPasswordAndEscapedSemicolon(t *testing.T) {
	cases := []struct {
		name      string
		raw       string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "明文 sslpassword 脱敏",
			raw:       "host=127.0.0.1 port=5432 user=nexus sslpassword=FAKE-SSL-KEY-PASS dbname=colab",
			forbidden: []string{"FAKE-SSL-KEY-PASS"},
			mustKeep:  []string{"host=127.0.0.1", "sslpassword=***", "dbname=colab"},
		},
		{
			name:      "无引号反斜杠转义空格密码防截断",
			raw:       `host=127.0.0.1 user=nexus password=FAKE\ TAIL\ SECRET dbname=colab`,
			forbidden: []string{"FAKE", "TAIL", "SECRET"},
			mustKeep:  []string{"host=127.0.0.1", "password=***", "dbname=colab"},
		},
		{
			name:      "无引号含分号密码防提前截断泄露后段",
			raw:       "host=127.0.0.1 user=nexus password=FAKE-HEAD;FAKE-TAIL-SECRET dbname=colab",
			forbidden: []string{"FAKE-HEAD", "FAKE-TAIL-SECRET"},
			mustKeep:  []string{"host=127.0.0.1", "password=***", "dbname=colab"},
		},
		{
			name:      "分号后紧邻合法键值对形态时保留后续参数",
			raw:       "host=127.0.0.1;password=FAKE-SEMI;sslpassword=FAKE-SSL;dbname=colab",
			forbidden: []string{"FAKE-SEMI", "FAKE-SSL"},
			mustKeep:  []string{"host=127.0.0.1;password=***;sslpassword=***;dbname=colab"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MaskDSN(tc.raw)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("MaskDSN 泄露明文片段 %q：got=%q", sec, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("MaskDSN 丢失预期上下文 %q：got=%q", keep, got)
				}
			}
		})
	}
}

// TestA45Migration0040FixesBackfillOrderingAndSpacedMetadata 验证 #1656-4 [P1]：
// 1）混合格式时间戳（空格、T、小数秒、Z、+08:00）下，0040 按真实 UTC 顺序纠正 0039 回填，且不改写运行时维护的账号观测；
// 2）带空格 JSON 元数据（{"enabled": true, ...}）与缺少 enabled 键的审计不会将在线节点保活误覆写为 0；
// 3）完整 0->40->0->40 升降级链与重复迁移严格幂等。
func TestA45Migration0040FixesBackfillOrderingAndSpacedMetadata(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "mig0040.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}

	// 回退到 0034，构造 0035 与 0038/0039 共同暴露的排序与空格元数据样本。
	if _, err := p.DownTo(ctx, 34); err != nil {
		t.Fatalf("回退至 0034 失败: %v", err)
	}
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO accounts(id, alias, email, created_at, updated_at) VALUES
		('acc-frac', '小数秒', 'f@example.invalid', '2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z'),
		('acc-space', '空格格式', 's@example.invalid', '2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z'),
		('acc-tz', '时区偏移', 't@example.invalid', '2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z');
		INSERT INTO audit_logs(id, resource, action, status, metadata_json, created_at) VALUES
		-- 字典序下 'Z' > '.' 会错选 old_sec，真实 UTC 较晚的是 new_frac
		('a-frac-old', 'acc-frac', 'account.sync_live', 'ok', '{"assignments_count":1,"tag":"old_sec"}', '2026-12-10T01:00:00Z'),
		('a-frac-new', 'acc-frac', 'account.sync_live', 'ok', '{"assignments_count":2,"tag":"new_frac"}', '2026-12-10T01:00:00.500Z'),
		-- 字典序下 'T' > ' ' 会错选 old_t，真实 UTC 较晚的是 new_space
		('a-sp-old', 'acc-space', 'account.sync_live', 'ok', '{"assignments_count":1,"tag":"old_t"}', '2026-12-10T01:00:00Z'),
		('a-sp-new', 'acc-space', 'account.sync_live', 'ok', '{"assignments_count":3,"tag":"new_space"}', '2026-12-10 02:00:00'),
		-- 字典序下 +08:00 的 10:00 > Z 的 05:00，但 10:00+08:00 实际是 02:00Z，早于 05:00Z
		('a-tz-old', 'acc-tz', 'account.sync_live', 'ok', '{"assignments_count":1,"tag":"old_plus8"}', '2026-12-10T10:00:00+08:00'),
		('a-tz-new', 'acc-tz', 'account.sync_live', 'ok', '{"assignments_count":4,"tag":"new_utc"}', '2026-12-10T05:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}

	if _, err := p.UpTo(ctx, 37); err != nil {
		t.Fatalf("升级至 0037 失败: %v", err)
	}
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes(id, name, gpu_type, status, keep_alive_enabled, last_heartbeat_at, created_at, updated_at) VALUES
		('n-spaced-on', '带空格开', 'T4', 'stopped', 0, '', '2026-12-10T00:00:00Z', '2026-12-10T05:00:00Z'),
		('n-missing-key', '缺键在线', 'T4', 'running', 1, '', '2026-12-10T00:00:00Z', '2026-12-10T05:00:00Z'),
		('n-tz-order', '时区排序', 'T4', 'stopped', 0, '', '2026-12-10T00:00:00Z', '2026-12-10T05:00:00Z');
		INSERT INTO audit_logs(id, resource, action, status, metadata_json, created_at) VALUES
		('k-spaced', 'n-spaced-on', 'pool.keep_alive_updated', 'ok', '{"enabled": true, "interval_seconds": 300}', '2026-12-10 01:00:00'),
		('k-missing', 'n-missing-key', 'pool.keep_alive_updated', 'ok', '{"interval_seconds": 300}', '2026-12-10 01:00:00'),
		-- 较早 10:00+08:00 (=02:00Z) 关闭，较晚 05:00Z 开启（带空格）
		('k-tz-old', 'n-tz-order', 'pool.keep_alive_updated', 'ok', '{"enabled":false}', '2026-12-10T10:00:00+08:00'),
		('k-tz-new', 'n-tz-order', 'pool.keep_alive_updated', 'ok', '{"enabled": true}', '2026-12-10T05:00:00Z');
	`); err != nil {
		t.Fatal(err)
	}

	// 先升到 0039，模拟运行时已按 InventoryObservation 格式写入观测（含未定位告警）。
	if _, err := p.UpTo(ctx, 39); err != nil {
		t.Fatalf("升级至 0039 失败: %v", err)
	}
	const runtimeObs = `{"assignments_count":2,"consumption_rate_hourly":2.73,"observed_at":"2026-12-15T04:21:20Z","unlocated":1,"notified_at":"2026-12-15T04:21:20Z"}`
	if _, err := st.SQL.ExecContext(ctx, `UPDATE accounts SET inventory_observation=?`, runtimeObs); err != nil {
		t.Fatal(err)
	}
	// 执行 0040 及之后全部迁移。
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("升级至最新版本失败: %v", err)
	}

	// 0040 不得用同步审计元数据覆盖运行时维护的观测，否则未定位实例告警与 observed_at 会丢失。
	for _, id := range []string{"acc-frac", "acc-space", "acc-tz"} {
		var got string
		if err := st.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation, '') FROM accounts WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != runtimeObs {
			t.Errorf("账号 %s 运行时观测被迁移改写：got=%q", id, got)
		}
	}

	// 验证 0039 带空格元数据、缺键在线保活与跨时区排序均被纠正。
	wantKA := map[string]sql.NullInt64{
		"n-spaced-on":   {Int64: 1, Valid: true},
		"n-missing-key": {Int64: 1, Valid: true},
		"n-tz-order":    {Int64: 1, Valid: true},
	}
	for id, want := range wantKA {
		var got sql.NullInt64
		if err := st.SQL.QueryRowContext(ctx, `SELECT keep_alive_manual FROM pool_nodes WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("节点 %s keep_alive_manual 错误：got=%v want=%v", id, got, want)
		}
	}

	// 验证完整 0->latest->0->latest 升降级链（空库测试避免样本外键干扰）完全可逆。
	cleanDB, err := Open(ctx, filepath.Join(t.TempDir(), "cycle.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanDB.Close()
	cp, err := goose.NewProvider(goose.DialectSQLite3, cleanDB.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cp.DownTo(ctx, 0); err != nil {
		t.Fatalf("全量降级至 0 失败: %v", err)
	}
	if _, err := cp.Up(ctx); err != nil {
		t.Fatalf("全量二次升级失败: %v", err)
	}
}

// TestA45GuardTrainingReservationScopedToSingleNode 验证 #1656-6 [P2]：
// GuardTrainingReservation 仅清理当前节点的过期护栏，绝不删除其他节点的过期记录，保持单节点锁隔离。
func TestA45GuardTrainingReservationScopedToSingleNode(t *testing.T) {
	ctx := t.Context()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "guard-scope.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes(id, name, gpu_type, status, last_heartbeat_at, created_at, updated_at) VALUES
		('node-a', 'A', 'T4', 'running', '', ?, ?),
		('node-b', 'B', 'T4', 'running', '', ?, ?);
		INSERT INTO training_node_guards(token, node_id, expires_at) VALUES
		('expired-a', 'node-a', 1),
		('expired-b', 'node-b', 1);
	`, now, now, now, now); err != nil {
		t.Fatal(err)
	}

	_, release, err := st.GuardTrainingReservation(ctx, "node-a")
	if err != nil {
		t.Fatalf("登记节点 A 训练保护失败: %v", err)
	}
	defer release()

	var cntAExpired, cntBExpired int
	if err := st.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM training_node_guards WHERE token = 'expired-a'`).Scan(&cntAExpired); err != nil {
		t.Fatal(err)
	}
	if err := st.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM training_node_guards WHERE token = 'expired-b'`).Scan(&cntBExpired); err != nil {
		t.Fatal(err)
	}
	if cntAExpired != 0 {
		t.Fatalf("当前节点 A 的过期护栏未被清理: cnt=%d", cntAExpired)
	}
	if cntBExpired != 1 {
		t.Fatalf("登记节点 A 时越权删除了其他节点 B 的过期护栏，破坏单节点锁隔离: cnt=%d", cntBExpired)
	}

	// 验证单节点清理语句在 SQLite 查询计划中命中 idx_training_node_guards_node 复合索引。
	var detail string
	rows, err := st.SQL.QueryContext(ctx, `EXPLAIN QUERY PLAN DELETE FROM training_node_guards WHERE node_id = ? AND expires_at <= ?`, "node-a", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, notused int
		var d string
		if err := rows.Scan(&id, &parent, &notused, &d); err != nil {
			t.Fatal(err)
		}
		detail += d + " "
	}
	if !strings.Contains(detail, "idx_training_node_guards_node") {
		t.Fatalf("单节点护栏清理查询计划未命中复合索引 idx_training_node_guards_node: %s", detail)
	}
}

type fakePGTimelineState struct {
	mu               sync.Mutex
	aligned          map[string]bool
	ddls             []string
	inTx             bool
	locked           bool
	lockTimeoutCount int
}

type fakePGTimelineDriver struct{ state *fakePGTimelineState }
type fakePGTimelineConnector struct{ state *fakePGTimelineState }
type fakePGTimelineConn struct{ state *fakePGTimelineState }

func (d *fakePGTimelineDriver) Open(_ string) (driver.Conn, error) {
	return &fakePGTimelineConn{state: d.state}, nil
}
func (fc fakePGTimelineConnector) Connect(_ context.Context) (driver.Conn, error) {
	return &fakePGTimelineConn{state: fc.state}, nil
}
func (fc fakePGTimelineConnector) Driver() driver.Driver {
	return &fakePGTimelineDriver{state: fc.state}
}
func (c *fakePGTimelineConn) Prepare(_ string) (driver.Stmt, error) {
	return nil, errors.New("not used")
}
func (c *fakePGTimelineConn) Close() error { return nil }
func (c *fakePGTimelineConn) Begin() (driver.Tx, error) {
	c.state.mu.Lock()
	c.state.inTx = true
	c.state.mu.Unlock()
	return c, nil
}
func (c *fakePGTimelineConn) Commit() error {
	c.state.mu.Lock()
	c.state.inTx = false
	c.state.mu.Unlock()
	return nil
}
func (c *fakePGTimelineConn) Rollback() error {
	c.state.mu.Lock()
	c.state.inTx = false
	c.state.mu.Unlock()
	return nil
}

func (c *fakePGTimelineConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "indcollation") || len(args) != 2 {
		return nil, errors.New("unexpected query: " + query)
	}
	idxName, _ := args[0].Value.(string)
	c.state.mu.Lock()
	ok := c.state.aligned[idxName]
	c.state.mu.Unlock()
	return &fakePGBoolRows{val: ok}, nil
}

func (c *fakePGTimelineConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	upper := strings.ToUpper(strings.TrimSpace(query))
	if c.state.inTx && strings.Contains(upper, "CONCURRENTLY") {
		return nil, errors.New("CREATE/DROP INDEX CONCURRENTLY 不能在事务块内执行")
	}
	if strings.HasPrefix(upper, "SET LOCAL LOCK_TIMEOUT") {
		c.state.lockTimeoutCount++
		return driver.RowsAffected(0), nil
	}
	if strings.Contains(query, "pg_advisory_lock(") {
		c.state.locked = true
		return driver.RowsAffected(0), nil
	}
	if strings.Contains(query, "pg_advisory_unlock(") {
		c.state.locked = false
		return driver.RowsAffected(0), nil
	}
	if !c.state.locked {
		return nil, errors.New("时间线索引重建未持有会话咨询锁")
	}
	c.state.ddls = append(c.state.ddls, query)
	if strings.HasPrefix(upper, "ALTER INDEX ") && strings.Contains(upper, " RENAME TO ") {
		for _, spec := range postgresTimelineCollateCSpecs {
			if strings.HasSuffix(strings.TrimSpace(query), " RENAME TO "+spec.Name) {
				c.state.aligned[spec.Name] = true
			}
		}
	}
	return driver.RowsAffected(0), nil
}

type fakePGBoolRows struct {
	val  bool
	done bool
}

func (r *fakePGBoolRows) Columns() []string { return []string{"aligned"} }
func (r *fakePGBoolRows) Close() error      { return nil }
func (r *fakePGBoolRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	dest[0] = r.val
	r.done = true
	return nil
}

// TestA45PostgresTimelineIndexesCollateCIdempotent 验证 #1656-5 [P2] 与 S62 零阻塞并发重建：
// PostgreSQL 模式下将 0025 时间线表达式索引幂等对齐为 COLLATE "C"，并与 0025 原始表达式保持一致，SQLite 零触碰。
func TestA45PostgresTimelineIndexesCollateCIdempotent(t *testing.T) {
	ctx := context.Background()

	// 校验 postgresUTCTimelineKeySQL 与迁移 0025_utc_timeline_indexes.sql 表达式完全一致。
	mig0025Bytes, err := fs.ReadFile(embeddedMigrations, "migrations/0025_utc_timeline_indexes.sql")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mig0025Bytes), postgresUTCTimelineKeySQL) {
		t.Fatal("postgresUTCTimelineKeySQL 与 0025_utc_timeline_indexes.sql 表达式不一致，可能导致索引失配")
	}

	state := &fakePGTimelineState{
		aligned: map[string]bool{
			"idx_ledger_mode_timeline": false,
			"idx_audit_timeline":       false,
		},
	}
	pgDB := sql.OpenDB(fakePGTimelineConnector{state: state})
	defer pgDB.Close()

	// 1. SQLite 方言严禁执行任何 PostgreSQL 索引重建。
	sqliteStore := &Store{SQL: pgDB, Dialect: DialectSQLite}
	if err := sqliteStore.ensurePostgresUTCTimelineCollateCIndexes(ctx); err != nil {
		t.Fatalf("SQLite 调用索引对齐钩子应直接跳过: %v", err)
	}
	if len(state.ddls) != 0 {
		t.Fatalf("SQLite 方言绝不能触发 PostgreSQL 索引重建: %v", state.ddls)
	}

	// 2. PostgreSQL 首次执行：为 2 条未对齐索引采用会话咨询锁 + 非事务 CONCURRENTLY 构建 + 短事务 RENAME 对齐。
	pgStore := &Store{SQL: pgDB, Dialect: DialectPostgres}
	if err := pgStore.ensurePostgresUTCTimelineCollateCIndexes(ctx); err != nil {
		t.Fatalf("PostgreSQL 时间线索引 COLLATE \"C\" 对齐失败: %v", err)
	}
	if state.lockTimeoutCount != 2 {
		t.Fatalf("期望 2 条索引重命名短事务各设 1 次 lock_timeout，实际 %d", state.lockTimeoutCount)
	}
	if state.locked {
		t.Fatal("重建结束后会话咨询锁必须已释放")
	}
	if len(state.ddls) != 8 {
		t.Fatalf("期望每条索引执行 4 条零阻塞 DDL（清临时+并发建+并发删旧+短事务重命名），共 8 条，实际 %d 条: %v", len(state.ddls), state.ddls)
	}
	for _, spec := range postgresTimelineCollateCSpecs {
		if !state.aligned[spec.Name] {
			t.Fatalf("索引 %s 未完成 COLLATE \"C\" 对齐", spec.Name)
		}
	}

	// 3. 第二次幂等重跑：全部已对齐，应 0 次 DDL。
	before := len(state.ddls)
	if err := pgStore.ensurePostgresUTCTimelineCollateCIndexes(ctx); err != nil {
		t.Fatalf("二次幂等重跑失败: %v", err)
	}
	if len(state.ddls) != before {
		t.Fatalf("幂等重跑不应再发出 DDL，新增了 %d 条", len(state.ddls)-before)
	}
}
