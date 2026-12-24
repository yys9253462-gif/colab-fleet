package racer

import (
	"context"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// ReviewProvider 只读核对账号。仅向引擎返回经申请线索核实的新实例，由引擎统一决定入池或释放。
type ReviewProvider interface {
	ReviewAllocation(context.Context, ReviewRequest) (ReviewSnapshot, error)
}

type ReviewRequest struct {
	manualEndpoint string
	MeasureFirst   []string // 前轮排队未实测的端点，按等待顺序先测。
	SkipMeasure    bool     // 仅用于收尾或停止释卡的复核，跳过多余的远端显存隧道实测。
	AccountID      string
	Mode           string
	Claims         []ReviewClaim
	Baseline       *ReviewSnapshot
}

// ReviewClaim 可在申请前写入并在重启后恢复。不能包含凭据、地址或响应正文。
type ReviewClaim struct {
	ExitID     string    `json:",omitempty"` // 仅存派发出口编号，用于将测量失败归因到原出口。
	PostIntent bool      // 旧网页已通过预检并登记待发送的 POST，单纯 GET 复用不作归属证明。
	ObservedAt time.Time // 本轮首次登记申请的时间，复核不能刷新这个时间戳。

	Resolved     bool   // 已收到明确的未分配回执，可删除此线索。
	ResetBinding bool   `json:"-"` // 异步通道降级回退同步前显式清空历史 Endpoint 与 Operation 绑定，不落盘
	Kind         string // cli、legacy 或 public
	Name         string // CLI 会话名
	Endpoint     string // 已知实例 ID 或端点
	NotebookHash string
	Operation    string // 公开接口的非敏感后台操作名称
	Accelerator  string
	Region       string
}

type ReviewSnapshot struct {
	BillingConflict error    `json:"-"` // 仅区分本轮清单少列和空清单仍在计费，不保存上游错误。
	Registered      []string `json:"-"` // 当前账号显卡池已登记的端点，仅用于同步基线、避免重复认领。

	ClosedPublicRuntimeIDs []string      `json:"-"`
	BoundClaims            []ReviewClaim `json:"-"` // 与 Owned 一一对应，持久化后才能入池或退卡。
	Owner                  string        // 登记身份的不可逆摘要，重绑其他账号时不能继承所有权。
	Kind                   string
	Endpoints              []string
	Rate                   float64
	Uncertain              bool
	UsageLagged            bool              `json:"-"` // 官方命令行用量滞后于会话清单时为真，禁止据此直接解除待核对隔离或充当稳定基线证据。
	Owned                  []*AllocateResult `json:"-"`

	// 仅进程内存传递的新鲜预检快照（严禁序列化进 review_json），供同轮并发批组 10 秒内免重复冷启复用。
	VerifiedAt    time.Time                         `json:"-"`
	VerifiedEmail string                            `json:"-"`
	CLISessions   []colab.CLIListedSession          `json:"-"`
	CLILocal      map[string]colab.CLIListedSession `json:"-"`
	CLIInfo       *colab.CCUInfo                    `json:"-"`
}
