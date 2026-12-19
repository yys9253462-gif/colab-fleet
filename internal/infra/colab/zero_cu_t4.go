package colab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"
)

// CLI 0.8.1 的 usage 会把小额正余额四舍五入成 0.00。
// 在同一个账号环境调用官方 usage 使用的 SDK 方法，保留原始精度。
const exactUsageScript = `import json, sys
from colab_cli.common import state
state.config_path = sys.argv[1]
info = state.client.get_consumption_user_info()
print(json.dumps({"balance": info.paid_compute_units_balance, "rate": info.consumption_rate_hourly, "count": info.assignments_count}, allow_nan=False))
`

func (p *CLIProfile) exactUsage(ctx context.Context) (*CCUInfo, error) {
	if p.nativeTransportEnabled() {
		return p.nativeUsage(ctx, nil)
	}
	bin, err := filepath.EvalSymlinks(p.bin)
	if err != nil {
		return nil, err
	}
	check, cancel := context.WithTimeout(ctx, time.Duration(cliRequestTimeoutSeconds()+5)*time.Second)
	defer cancel()
	cmd := p.profileCommand(check, siblingPython(bin), []string{"-I", "-c", exactUsageScript, filepath.Join(p.home, "sessions.json")}, nil)
	if cmd.Err != nil {
		cmd.closeBridge()
		return nil, cmd.Err
	}
	var out cliOutput
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		if check.Err() != nil {
			return nil, check.Err()
		}
		return nil, errors.New("无法从此 CLI 的 Python 环境获取官方用量，请检查账号授权、网络和 CLI 安装")
	}
	var raw struct {
		Balance *float64 `json:"balance"`
		Rate    *float64 `json:"rate"`
		Count   *int     `json:"count"`
	}
	if out.overflow || json.Unmarshal([]byte(out.String()), &raw) != nil ||
		raw.Balance == nil || raw.Rate == nil || raw.Count == nil ||
		math.IsNaN(*raw.Balance) || math.IsInf(*raw.Balance, 0) || *raw.Balance < 0 ||
		math.IsNaN(*raw.Rate) || math.IsInf(*raw.Rate, 0) || *raw.Rate < 0 || *raw.Count < 0 {
		return nil, errCLIReply
	}
	return &CCUInfo{CurrentBalance: *raw.Balance, ConsumptionRateHourly: *raw.Rate, AssignmentsCount: *raw.Count}, nil
}

// AllocateZeroCUT4 在同一个直连账号锁内确认官方余额，只申请一次标准 T4。
// 分配后若能把官方小时费率归属到该卡就返回费率，查询失败仍返回卡句柄以便入池或释放。
func (p *CLIProfile) AllocateZeroCUT4(ctx context.Context, name, registeredEmail string, receipt *AllocationReceipt) (*CLIListedSession, float64, error) {
	if p.UsesWebADC() || !cliName.MatchString(name) || strings.TrimSpace(registeredEmail) == "" {
		return nil, 0, errors.New("0 CU 档位需要原生 CLI 账号和有效会话名")
	}
	// 0 CU T4 档位严格仅走传统直连同步通道，绝不继承配额项目，防止误入公开异步接口。
	direct := &CLIProfile{bin: p.bin, home: p.home, directOnly: true}
	unlock, err := direct.lock(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer unlock()
	identity, err := direct.whoAmI(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("无法核对所选账号身份，未提交 T4 申请：%w", err)
	}
	if !strings.EqualFold(identity.Email, registeredEmail) {
		return nil, 0, fmt.Errorf("%w：未提交 T4 申请", ErrCLIIdentityMismatch)
	}
	local, err := direct.localSessionIndex()
	if err != nil {
		return nil, 0, fmt.Errorf("无法核对本地 CLI 会话，未提交 T4 申请：%w", err)
	}
	before, err := direct.sessions(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("无法核对已有 CLI 会话，未提交 T4 申请：%w", err)
	}
	if len(before) != 0 {
		return nil, 0, errors.New("账号已有运行时，未提交 T4 申请")
	}
	if len(local) != 0 {
		return nil, 0, errors.New("账号本地仍存在未清理会话别名，未提交 T4 申请")
	}
	usage, err := direct.exactUsage(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("无法确认官方余额为 0，未提交 T4 申请：%w", err)
	}
	if usage.CurrentBalance != 0 {
		return nil, 0, fmt.Errorf("官方余额为 %g CU，未提交 T4 申请", usage.CurrentBalance)
	}
	if usage.AssignmentsCount != 0 {
		return nil, 0, errors.New("官方报告账号仍有运行时，未提交 T4 申请")
	}
	if usage.ConsumptionRateHourly > 0 {
		return nil, 0, fmt.Errorf("%w：官方清单为空但仍报告燃速 %.2f CU/小时，未提交 T4 申请", ErrUnlocatedRate, usage.ConsumptionRateHourly)
	}
	direct.initialIdentity.Store(&identity.Email)
	baseline := &cliBillingBaseline{known: map[string]string{}}
	session, err := direct.allocateDirectLocked(ctx, name, "T4", false, receipt, before, local, baseline)
	if err != nil {
		return nil, 0, err
	}
	// 不让迟到的费率确认阻塞已分配实例的归属或补释。
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	after, err := direct.exactUsage(check)
	if err == nil && after.AssignmentsCount == 1 {
		return session, after.ConsumptionRateHourly, nil
	}
	return session, 0, nil
}
