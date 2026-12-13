package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 按用户配置的主机和端口记录首次握手的公开指纹。命中时只读，不记录登录凭据。
func sshHostVerifier(store *db.Store) colab.SSHHostVerifier {
	return func(ctx context.Context, host, fingerprint string) error {
		key := "ssh_host_pin_" + core.HashToken(host)
		var raw, prior string
		read := func() error {
			return store.Reader().QueryRowContext(ctx, "SELECT value_json FROM system_settings WHERE key=?", key).Scan(&raw)
		}
		err := read()
		if errors.Is(err, sql.ErrNoRows) {
			data, _ := json.Marshal(fingerprint)
			err = db.RunWithRetry(ctx, 3, func() error {
				_, e := store.SQL.ExecContext(ctx, "INSERT INTO system_settings (key,value_json,updated_at) VALUES (?,?,?) ON CONFLICT(key) DO NOTHING", key, string(data), core.UTCNowISO())
				return e
			})
			if err == nil {
				err = read()
			}
		}
		if err != nil {
			return fmt.Errorf("读取 SSH 主机指纹失败: %w", err)
		}
		if json.Unmarshal([]byte(raw), &prior) != nil || prior == "" || prior != fingerprint {
			return errors.New("自有主机 SSH 指纹与首次连接不一致，已中止连接，请先核实主机身份")
		}
		return nil
	}
}
