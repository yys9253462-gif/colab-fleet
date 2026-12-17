package colab

// ProxyFailedError 标识附带代理断流语义的错误，供抢卡引擎与编排层经 errors.As 识别并同步熔断坏代理，
// 同时避免将待核对错误直接包装为 ErrCLIProxyFailed 而误降级为普通代理路由错。
type ProxyFailedError interface {
	error
	ProxyFailed() bool
}

// VerifiedNoExtraError 标识已发出的官方命令行申请在取消后经连续三次清单与用量核对确认云端无新增实例。
type VerifiedNoExtraError interface {
	error
	VerifiedNoExtra() bool
}

// PeerPreflightSkippedError 标识并发批组首路预检失败时未实际拨号的同伴跳过错误；
// 调用方优先以 errors.Is(err, ErrAllocationPeerPreflightSkipped) 判断，本接口供编译期与兼容校验使用。
type PeerPreflightSkippedError interface {
	error
	PeerPreflightSkipped() bool
}

// StopRetryOnlyError 标识批组因同批胜卡、降级卡、限流、配额、鉴权或代理核清而仅抑制本路换档，无待核对风险。
type StopRetryOnlyError interface {
	error
	StopRetryOnly() bool
}

// HasUnconfirmedError 标识批组内存在尚未确认归属或释放的待核对不确定路，需隔离该账号待复核。
type HasUnconfirmedError interface {
	error
	HasUnconfirmed() bool
}
