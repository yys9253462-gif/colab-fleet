package auth

import "context"

// PublicEntryReady 仅供本机监听器决定是否开放入口。匿名状态接口会隐藏默认口令标志，不能用作门禁。
func (s *Service) PublicEntryReady(ctx context.Context) (bool, error) {
	var ready bool
	err := s.store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM admin_auth WHERE id=1 AND using_default_password=0)`).Scan(&ready)
	return ready, err
}
