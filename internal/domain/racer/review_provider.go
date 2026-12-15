package racer

import "context"

// ReviewProvider 只读核对账号。仅向引擎返回经申请线索核实的新实例，由引擎统一决定入池或释放。
type ReviewProvider interface {
	ReviewAllocation(context.Context, ReviewRequest) (ReviewSnapshot, error)
}

type ReviewRequest struct {
	AccountID string
	Mode      string
	Claims    []ReviewClaim
	Baseline  *ReviewSnapshot
}

// ReviewClaim 可在申请前写入并在重启后恢复。不能包含凭据、地址或响应正文。
type ReviewClaim struct {
	Resolved     bool   // 已收到明确的未分配回执，可删除此线索。
	Kind         string // cli、legacy 或 public
	Name         string // CLI 会话名
	Endpoint     string // 已知实例 ID 或端点
	NotebookHash string
	Operation    string // 公开接口的非敏感后台操作名称
	Accelerator  string
	Region       string
}

type ReviewSnapshot struct {
	BoundClaims []ReviewClaim `json:"-"` // 与 Owned 一一对应，持久化后才能入池或退卡。
	Owner       string        // 登记身份的不可逆摘要，重绑其他账号时不能继承所有权。
	Kind        string
	Endpoints   []string
	Rate        float64
	Uncertain   bool
	Owned       []*AllocateResult `json:"-"`
}
