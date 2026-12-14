// 本文件对 Redis 分布式限流脚本（Redis 5/6 复制兼容、跨窗口串计数防护、真实 PTTL 退避时长）、
// 分布式锁自动续租脚本以及 Redis 连接串解析失败脱敏进行真实行为测试。
package bus

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestRedisIncrWindowRedis56ReplicateCommandsAndNegativeControl(t *testing.T) {
	srv := startMiniRedis(t)
	srv.strictRedis6Replication = true

	var clockMu sync.Mutex
	curTime := time.UnixMilli(1_800_000_020_000) // 距离下一 60 秒窗口还剩 40 秒
	srv.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建测试 Redis 总线失败: %v", err)
	}
	rb := rawBus.(*RedisBus)
	defer rb.Close()

	// 1. 修复后的 incrWindowScript 在严格 Redis 5/6 模式下必须执行成功。
	cnt, rem, err := rb.IncrWindow(ctx, "gwkey:k-r56", time.Minute)
	if err != nil {
		t.Fatalf("严格 Redis 5/6 复制模式下执行限流脚本失败: %v", err)
	}
	if cnt != 1 || rem != 40*time.Second {
		t.Fatalf("首次窗口计数或剩余退避时长不符: cnt=%d rem=%v want=(1, 40s)", cnt, rem)
	}

	// 2. 阳性对照：不调用 redis.replicate_commands() 的旧版脚本在同服务端必报 Redis 5/6 拒绝写错误。
	legacyScript := redis.NewScript(`
local now = redis.call("TIME")
local ms = now[1]*1000 + math.floor(now[2]/1000)
local window = tonumber(ARGV[1])
local ttl = window - ms%window
local count = redis.call("INCR", KEYS[1])
if count == 1 or redis.call("PTTL", KEYS[1]) < 0 then
	redis.call("PEXPIRE", KEYS[1], ttl)
end
return {count, ttl}
`)
	_, legacyErr := legacyScript.Run(ctx, rb.client, []string{"colab_nexus:rate:legacy:k-r56:60000"}, int64(60000)).Int64Slice()
	if legacyErr == nil || !strings.Contains(legacyErr.Error(), "Write commands not allowed after non deterministic commands") {
		t.Fatalf("阳性对照失败：未开启命令级复制的旧脚本应被 Redis 5/6 拒绝，实际 err=%v", legacyErr)
	}

	// 3. 兼容前瞻：当 redis.replicate_commands 不存在时，脚本条件判断仍可正常执行不报错。
	srv.mu.Lock()
	srv.hideReplicateCommands = true
	srv.mu.Unlock()
	srv.strictRedis6Replication = false
	cnt2, rem2, err := rb.IncrWindow(ctx, "gwkey:k-r56", time.Minute)
	if err != nil {
		t.Fatalf("无 replicate_commands 接口时限流脚本应平滑降级，实际: %v", err)
	}
	if cnt2 != 2 || rem2 != 40*time.Second {
		t.Fatalf("同窗口二次计数异常: cnt=%d rem=%v want=(2, 40s)", cnt2, rem2)
	}
}

func TestRedisIncrWindowBoundaryNoCrossBucketLeakAndRealPTTL(t *testing.T) {
	srv := startMiniRedis(t)
	srv.strictRedis6Replication = true
	// 故意引入 5 毫秒过期抖动，模拟上个窗口 PEXPIRE 晚于下一窗口起点才到期的真实边界竞态。
	srv.expireLag = 5 * time.Millisecond

	var clockMu sync.Mutex
	curTime := time.UnixMilli(1_800_000_059_999) // 窗口 30000000 的最后 1 毫秒
	setTime := func(ms int64) {
		clockMu.Lock()
		curTime = time.UnixMilli(ms)
		clockMu.Unlock()
	}
	srv.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}

	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建测试 Redis 总线失败: %v", err)
	}
	rb := rawBus.(*RedisBus)
	defer rb.Close()

	// 在旧窗口末尾连打 3 次，此时键的真实到期时间为 1_800_000_060_005（因 5ms 过期抖动落入下一窗口）。
	for want := int64(1); want <= 3; want++ {
		cnt, rem, callErr := rb.IncrWindow(ctx, "gwkey:edge", time.Minute)
		if callErr != nil {
			t.Fatalf("旧窗口第 %d 次计数失败: %v", want, callErr)
		}
		if cnt != want {
			t.Fatalf("旧窗口计数不符: got=%d want=%d", cnt, want)
		}
		if rem != 6*time.Millisecond {
			t.Fatalf("应返回键的真实剩余生命周期 6ms（1ms+5ms 抖动），实际 %v", rem)
		}
	}

	// 跨入新窗口首毫秒（1_800_000_060_000）：旧键此时仍未过期，绝不可把旧窗口计数 3 累加为 4！
	setTime(1_800_000_060_000)
	cntNew, remNew, err := rb.IncrWindow(ctx, "gwkey:edge", time.Minute)
	if err != nil {
		t.Fatalf("跨窗口首次计数失败: %v", err)
	}
	if cntNew != 1 {
		t.Fatalf("跨窗口临界发生串计数泄露：got=%d want=1", cntNew)
	}
	if remNew != 60*time.Second {
		t.Fatalf("新窗口起点剩余退避时长应校准为 60s，实际 %v", remNew)
	}

	// 关闭抖动，验证同窗口推进 45 秒后返回真实 PTTL=15s，且支持缩短真实 PTTL 后如实反映退避秒数。
	srv.mu.Lock()
	srv.expireLag = 0
	srv.mu.Unlock()

	setTime(1_800_000_120_000) // 新窗口起点
	cnt, rem, err := rb.IncrWindow(ctx, "gwkey:pttl", time.Minute)
	if err != nil || cnt != 1 || rem != 60*time.Second {
		t.Fatalf("新窗口起点计数异常: cnt=%d rem=%v err=%v", cnt, rem, err)
	}

	setTime(1_800_000_165_000) // 前进 45 秒，真实 PTTL 应剩 15 秒
	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:pttl", time.Minute)
	if err != nil || cnt != 2 || rem != 15*time.Second {
		t.Fatalf("窗口推进 45 秒后应返回真实 PTTL=15s: cnt=%d rem=%v err=%v", cnt, rem, err)
	}

	// 人工将键的真实过期时间缩短至 1200ms，验证脚本依据真实 PTTL 返回 1200ms 而非按公式误报 15s。
	fullKey := "colab_nexus:rate:v3:gwkey:pttl:60000"
	srv.mu.Lock()
	h := srv.hashes[fullKey]
	h.expire = time.UnixMilli(1_800_000_165_000 + 1200)
	srv.hashes[fullKey] = h
	srv.mu.Unlock()

	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:pttl", time.Minute)
	if err != nil || cnt != 3 || rem != 1200*time.Millisecond {
		t.Fatalf("应返回键的真实 PTTL=1200ms 而非固定公式时长: cnt=%d rem=%v err=%v", cnt, rem, err)
	}

	// 模拟键丢失 TTL（PTTL=-1）时自动自愈补齐过期时间，避免永久限死。
	srv.mu.Lock()
	h = srv.hashes[fullKey]
	h.expire = time.Time{}
	srv.hashes[fullKey] = h
	srv.mu.Unlock()

	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:pttl", time.Minute)
	if err != nil || cnt != 4 || rem != 15*time.Second {
		t.Fatalf("PTTL 丢失自愈失败: cnt=%d rem=%v err=%v", cnt, rem, err)
	}

	// 模拟时钟异常导致 PTTL 超过整窗（如 5 分钟），脚本必须收口回当前窗口真实剩余时长 15s。
	srv.mu.Lock()
	h = srv.hashes[fullKey]
	h.expire = time.UnixMilli(1_800_000_165_000).Add(5 * time.Minute)
	srv.hashes[fullKey] = h
	srv.mu.Unlock()

	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:pttl", time.Minute)
	if err != nil || cnt != 5 || rem != 15*time.Second {
		t.Fatalf("超窗 PTTL 校准失败: cnt=%d rem=%v err=%v", cnt, rem, err)
	}

	// 模拟时钟回拨跨回上一窗口：必须保持单调不回退（绝不清零已消耗配额），且将异常/超窗 PTTL 收口为整窗上限防提前放水。
	setTime(1_800_000_119_500) // 回拨至上一窗口最后 500ms
	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:pttl", time.Minute)
	if err != nil || cnt != 6 || rem != time.Minute {
		t.Fatalf("时钟回拨跨窗口应保持单调累加并收口 PTTL 为整窗上限: cnt=%d rem=%v err=%v", cnt, rem, err)
	}

	// 时钟重新前进回到原窗口（30000002）：沿用原桶继续累加，严禁二次清零。
	setTime(1_800_000_120_500)
	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:pttl", time.Minute)
	if err != nil || cnt != 7 || rem <= 0 || rem > time.Minute {
		t.Fatalf("时钟回拨后重回原窗口不应重置计数: cnt=%d rem=%v err=%v", cnt, rem, err)
	}

	// 时钟真正推进到下一窗口（30000003）：正常开启新窗口并将计数重置为 1。
	setTime(1_800_000_180_000)
	cnt, rem, err = rb.IncrWindow(ctx, "gwkey:pttl", time.Minute)
	if err != nil || cnt != 1 || rem != time.Minute {
		t.Fatalf("推进至下一新窗口应重置计数为 1 并校准 60s TTL: cnt=%d rem=%v err=%v", cnt, rem, err)
	}
}

func TestRedisIncrWindowUpgradeSafetyAndInputValidation(t *testing.T) {
	srv := startMiniRedis(t)
	srv.strictRedis6Replication = true
	ctx := context.Background()

	// 预埋 v2.2.27 遗留的纯字符串限流键，验证滚动升级不会触发 WRONGTYPE 报错。
	srv.mu.Lock()
	srv.kv["colab_nexus:rate:v2:gwkey:upgrade:60000"] = miniKVEntry{
		val:    "99",
		expire: time.Now().Add(time.Minute),
	}
	srv.mu.Unlock()

	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建测试 Redis 总线失败: %v", err)
	}
	rb := rawBus.(*RedisBus)
	defer rb.Close()

	cnt, rem, err := rb.IncrWindow(ctx, "gwkey:upgrade", time.Minute)
	if err != nil {
		t.Fatalf("滚动升级存在旧版字符串键时限流不应报 WRONGTYPE: %v", err)
	}
	if cnt != 1 || rem <= 0 || rem > time.Minute {
		t.Fatalf("升级后新窗口计数异常: cnt=%d rem=%v", cnt, rem)
	}

	// 反向入参校验：空键、空白键、非正窗口、已关闭总线必须全部拦截。
	if _, _, err := rb.IncrWindow(ctx, "", time.Minute); err == nil {
		t.Fatal("空限流键必须返回错误")
	}
	if _, _, err := rb.IncrWindow(ctx, "   ", time.Minute); err == nil {
		t.Fatal("纯空白限流键必须返回错误")
	}
	if _, _, err := rb.IncrWindow(ctx, "gwkey:ok", 0); err == nil {
		t.Fatal("零窗口必须返回错误")
	}
	if _, _, err := rb.IncrWindow(ctx, "gwkey:ok", -time.Second); err == nil {
		t.Fatal("负窗口必须返回错误")
	}
	_ = rb.Close()
	if _, _, err := rb.IncrWindow(ctx, "gwkey:ok", time.Minute); err == nil {
		t.Fatal("已关闭总线执行限流必须返回错误")
	}
}

func TestRedisBusTryLockRenewingExecutesRealExtendLua(t *testing.T) {
	srv := startMiniRedis(t)
	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建测试 Redis 总线失败: %v", err)
	}
	rb := rawBus.(*RedisBus)
	defer rb.Close()

	release, ok, err := rb.TryLockRenewing(ctx, "job:renew-real", 120*time.Millisecond, time.Second)
	if err != nil || !ok {
		t.Fatalf("RedisBus.TryLockRenewing 首次加锁失败: ok=%v err=%v", ok, err)
	}
	time.Sleep(320 * time.Millisecond)
	if _, stolen, err := rb.TryLock(ctx, "job:renew-real", time.Second); err != nil || stolen {
		t.Fatalf("自动续租期间锁被他人抢占，extendLockScript 未生效: stolen=%v err=%v", stolen, err)
	}
	release()
	rel2, ok2, err := rb.TryLock(ctx, "job:renew-real", time.Second)
	if err != nil || !ok2 {
		t.Fatalf("主动释放后应可重新获取锁: ok=%v err=%v", ok2, err)
	}
	rel2()
}

func TestRedisURLParseErrorNeverLeaksPassword(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		rawURL    string
		forbidden []string
	}{
		{
			name:      "密码含未转义百分号触发 url.Parse 失败",
			rawURL:    "redis://admin:FAKE%RD%SECRET-TEST-ONLY@127.0.0.1:6379/0",
			forbidden: []string{"FAKE", "SECRET", "%RD", "%SE", "TEST-ONLY"},
		},
		{
			name:      "密码含未转义斜杠触发端口解析失败",
			rawURL:    "redis://admin:FAKE-SLASH-SECRET/sub@127.0.0.1:6379/0",
			forbidden: []string{"FAKE-SLASH-SECRET", "sub@"},
		},
		{
			name:      "密码含数字后接斜杠触发 redis.ParseURL 库号解析失败",
			rawURL:    "redis://admin:6379/FAKE-DBPATH-SECRET@127.0.0.1:6379/0",
			forbidden: []string{"FAKE-DBPATH-SECRET"},
		},
		{
			name:      "非法查询参数与明文密码共存",
			rawURL:    "redis://admin:FAKE-QUERY-SECRET@127.0.0.1:6379/0?unknown_bad_opt=1",
			forbidden: []string{"FAKE-QUERY-SECRET", "unknown_bad_opt"},
		},
		{
			name:      "含控制字符的畸形密码",
			rawURL:    "redis://admin:FAKE-CTRL-SECRET\x7f@127.0.0.1:6379/0",
			forbidden: []string{"FAKE-CTRL-SECRET"},
		},
		{
			name:      "缺少协议头导致敏感串被误判为协议名",
			rawURL:    "FAKE-SCHEME-SECRET:6379/0",
			forbidden: []string{"FAKE-SCHEME-SECRET"},
		},
		{
			name:      "数字前缀密码含未转义井号被错解析为片段",
			rawURL:    "redis://admin:12345#FAKE-HASH-SECRET@127.0.0.1:6379/0",
			forbidden: []string{"12345", "FAKE-HASH-SECRET", "admin:12345"},
		},
		{
			name:      "无用户名数字前缀密码含未转义井号",
			rawURL:    "redis://:54321#FAKE-NOUSER-HASH@127.0.0.1:6379/0",
			forbidden: []string{"54321", "FAKE-NOUSER-HASH"},
		},
		{
			name:      "数字前缀密码含未转义问号被错解析为查询串",
			rawURL:    "redis://admin:23456?FAKE-QMARK-SECRET@127.0.0.1:6379/0",
			forbidden: []string{"23456", "FAKE-QMARK-SECRET", "admin:23456"},
		},
		{
			name:      "无用户名数字前缀密码含未转义问号",
			rawURL:    "redis://:65432?FAKE-NOUSER-QMARK@127.0.0.1:6379/0",
			forbidden: []string{"65432", "FAKE-NOUSER-QMARK"},
		},
		{
			name:      "密码同时含未转义艾特与井号致中间段错落主机字段",
			rawURL:    "redis://admin:FAKE1@FAKE2#FAKE3@127.0.0.1:6379/0",
			forbidden: []string{"FAKE1", "FAKE2", "FAKE3"},
		},
		{
			name:      "密码同时含未转义艾特与问号致中间段错落主机字段",
			rawURL:    "redis://admin:FAKE4@FAKE5?FAKE6@127.0.0.1:6379/0",
			forbidden: []string{"FAKE4", "FAKE5", "FAKE6"},
		},
		{
			name:      "套接字连接串密码含未转义斜杠与艾特",
			rawURL:    "unix://admin:12345/FAKE-UNIX-SECRET@/run/redis.sock",
			forbidden: []string{"12345", "FAKE-UNIX-SECRET"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, parseErr := ParseAndValidateRedisURL(tc.rawURL)
			if !errors.Is(parseErr, ErrInvalidRedisURL) {
				t.Fatalf("ParseAndValidateRedisURL 应返回 ErrInvalidRedisURL，实际: %v", parseErr)
			}
			_, factoryErr := NewBusFromURL(ctx, tc.rawURL)
			if !errors.Is(factoryErr, ErrInvalidRedisURL) {
				t.Fatalf("NewBusFromURL 应返回 ErrInvalidRedisURL，实际: %v", factoryErr)
			}
			masked := MaskRedisURL(tc.rawURL)

			for _, secret := range tc.forbidden {
				if strings.Contains(parseErr.Error(), secret) {
					t.Fatalf("安全断言失败：ParseAndValidateRedisURL 报错泄露敏感片段 %q：%s", secret, parseErr.Error())
				}
				if strings.Contains(factoryErr.Error(), secret) {
					t.Fatalf("安全断言失败：NewBusFromURL 报错泄露敏感片段 %q：%s", secret, factoryErr.Error())
				}
				if strings.Contains(masked, secret) {
					t.Fatalf("安全断言失败：MaskRedisURL 泄露敏感片段 %q：%s", secret, masked)
				}
			}
		})
	}
}
