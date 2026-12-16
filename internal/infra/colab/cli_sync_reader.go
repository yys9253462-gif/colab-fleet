package colab

import (
	"context"
	"strings"
	"sync"
)

type syncInventoryKey struct{}

// WithSyncInventory 指定本轮用量查询需要配套的运行时清单。闲置账号单独更新权益时不加此标记。
func WithSyncInventory(ctx context.Context) context.Context {
	return context.WithValue(ctx, syncInventoryKey{}, true)
}

type syncInventory struct {
	items []CLIListedSession
	err   error
}

// CLIAccountReader 只供同一轮账单同步使用，不能在共享的 CLIProfile 上缓存清单。
type CLIAccountReader struct {
	*CLIProfile
	email string
	mu    sync.Mutex
	first *syncInventory
}

func (p *CLIProfile) AccountReader(email string) *CLIAccountReader {
	return &CLIAccountReader{CLIProfile: p, email: strings.TrimSpace(email)}
}

func (p *CLIProfile) verifySyncIdentity(ctx context.Context, email string) error {
	id, err := p.whoAmI(ctx)
	if err != nil {
		return err
	}
	if !strings.EqualFold(id.Email, email) {
		return ErrCLIIdentityMismatch
	}
	return nil
}

func (r *CLIAccountReader) UsageWithEntitlements(ctx context.Context) (*CCUInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.first = nil
	if r.email == "" {
		return nil, ErrCLIIdentityMismatch
	}
	var first *syncInventory
	if want, _ := ctx.Value(syncInventoryKey{}).(bool); want {
		first = &syncInventory{}
	}
	info, err := r.readUsageAndInventory(ctx, r.email, first)
	if err == nil {
		r.first = first
	}
	return info, err
}

func (r *CLIAccountReader) Sessions(ctx context.Context) ([]CLIListedSession, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if first := r.first; first != nil {
		r.first = nil
		return first.items, first.err
	}
	// 核对消失的端点时必须重读云端，不能把同一份清单当作两次证据。
	unlock, err := r.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := r.verifySyncIdentity(ctx, r.email); err != nil {
		return nil, err
	}
	return r.sessions(ctx)
}
