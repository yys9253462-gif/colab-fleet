package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// ErrSSHHostPinCorrupted 表示数据库中存储的自有 SSH 主机指纹记录格式损坏，供查看接口返回清晰状态引导面板重置。
var ErrSSHHostPinCorrupted = errors.New("SSH 主机指纹记录已损坏")

// SSHHostPin 描述已钉扎的自有 SSH 主机公开指纹与公钥算法元数据（不含任何登录凭据）。
type SSHHostPin struct {
	Host        string `json:"host"`
	Fingerprint string `json:"fingerprint"`
	KeyType     string `json:"key_type,omitempty"`
	PinnedAt    string `json:"pinned_at,omitempty"`
}

func sshHostPinSettingKey(target string) string {
	return "ssh_host_pin_" + core.HashToken(target)
}

// legacyRawSSHHostPinKey 返回旧版未剥离 IPv6 方括号/未规范化 IP 时可能落库的兼容键名；若与新键一致则返回空串。
func legacyRawSSHHostPinKey(host string, port int, canonicalTarget string) string {
	if port <= 0 {
		port = 22
	}
	rawHost := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if rawHost == "" {
		return ""
	}
	rawTarget := net.JoinHostPort(rawHost, strconv.Itoa(port))
	if rawTarget == canonicalTarget {
		return ""
	}
	return sshHostPinSettingKey(rawTarget)
}

// decodeSSHHostPin 同时兼容旧版纯 JSON 字符串指纹（如 "SHA256:..."）与新版结构化 SSHHostPin 元数据。
func decodeSSHHostPin(raw, target string) (SSHHostPin, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return SSHHostPin{}, errors.New("SSH 主机指纹记录为空")
	}
	var legacyFP string
	if err := json.Unmarshal([]byte(trimmed), &legacyFP); err == nil {
		fp := strings.TrimSpace(legacyFP)
		if fp == "" {
			return SSHHostPin{}, errors.New("SSH 主机指纹内容为空")
		}
		return SSHHostPin{Host: target, Fingerprint: fp}, nil
	}
	var pin SSHHostPin
	if err := json.Unmarshal([]byte(trimmed), &pin); err != nil {
		return SSHHostPin{}, err
	}
	pin.Fingerprint = strings.TrimSpace(pin.Fingerprint)
	pin.KeyType = strings.TrimSpace(pin.KeyType)
	pin.PinnedAt = strings.TrimSpace(pin.PinnedAt)
	if strings.TrimSpace(pin.Host) == "" {
		pin.Host = target
	}
	if pin.Fingerprint == "" {
		return SSHHostPin{}, errors.New("SSH 主机指纹记录缺少有效指纹")
	}
	return pin, nil
}

// sshHostVerifier 按规范化后的主机与端口记录首次握手的公开指纹与公钥算法；
// 命中规范新键时只读，未命中新键但存在历史未规范化旧键时先严格比对指纹再平滑迁移回填新键，杜绝过渡期静默覆盖历史钉扎。
func sshHostVerifier(store *db.Store) colab.SSHHostVerifier {
	return func(ctx context.Context, host, fingerprint string) error {
		if store == nil || store.SQL == nil {
			return errors.New("未初始化 SSH 主机指纹存储，已中止连接")
		}
		target, normErr := colab.NormalizeSSHHostTargetString(host)
		if normErr != nil {
			return fmt.Errorf("SSH 主机目标地址不合法：%w", normErr)
		}
		fp := strings.TrimSpace(fingerprint)
		if fp == "" {
			return errors.New("SSH 主机返回了空公钥指纹，已中止连接")
		}
		keyType := colab.SSHHostKeyTypeFromContext(ctx)
		key := sshHostPinSettingKey(target)
		legacyTarget := strings.TrimSpace(colab.SSHLegacyHostTargetFromContext(ctx))
		legacyKey := ""
		if legacyTarget != "" && legacyTarget != target {
			legacyKey = sshHostPinSettingKey(legacyTarget)
		}

		readByKey := func(q interface {
			QueryRowContext(context.Context, string, ...any) *sql.Row
		}, k string) (string, error) {
			var v string
			err := q.QueryRowContext(ctx, "SELECT value_json FROM system_settings WHERE key=?", k).Scan(&v)
			return v, err
		}

		raw, err := readByKey(store.Reader(), key)
		migratedFromLegacy := false
		if errors.Is(err, sql.ErrNoRows) && legacyKey != "" {
			legacyRaw, legacyErr := readByKey(store.Reader(), legacyKey)
			if legacyErr == nil {
				raw = legacyRaw
				err = nil
				migratedFromLegacy = true
			} else if !errors.Is(legacyErr, sql.ErrNoRows) {
				err = legacyErr
			}
		}

		if errors.Is(err, sql.ErrNoRows) {
			record := SSHHostPin{
				Host:        target,
				Fingerprint: fp,
				KeyType:     keyType,
				PinnedAt:    core.UTCNowISO(),
			}
			data, mErr := json.Marshal(record)
			if mErr != nil {
				return fmt.Errorf("序列化 SSH 主机指纹失败: %w", mErr)
			}
			err = db.RunWithRetry(ctx, 3, func() error {
				_, e := store.SQL.ExecContext(
					ctx,
					"INSERT INTO system_settings (key,value_json,updated_at) VALUES (?,?,?) ON CONFLICT(key) DO NOTHING",
					key, string(data), record.PinnedAt,
				)
				return e
			})
			if err == nil {
				// 刚插入或并发冲突后必须走主写库复读，彻底避开主从只读副本复制延迟引起的误报。
				raw, err = readByKey(store.SQL, key)
			}
		}
		if err != nil {
			return fmt.Errorf("读取 SSH 主机指纹失败: %w", err)
		}
		prior, decErr := decodeSSHHostPin(raw, target)
		if decErr != nil {
			return errors.New("自有主机 SSH 指纹记录已损坏，已中止连接，请先核实主机身份并重置指纹")
		}
		if prior.Fingerprint != fp {
			if prior.KeyType != "" && keyType != "" && prior.KeyType != keyType {
				return fmt.Errorf(
					"自有主机 SSH 指纹与首次连接不一致（已钉扎算法 %s，本次协商算法 %s），已中止连接，请先核实主机身份；若确为主机多密钥算法切换或系统重装，请在面板重置该节点的 SSH 主机指纹",
					prior.KeyType, keyType,
				)
			}
			return errors.New("自有主机 SSH 指纹与首次连接不一致，已中止连接，请先核实主机身份；若主机已重装或更换密钥，请在面板重置该节点的 SSH 主机指纹")
		}
		if migratedFromLegacy {
			// 旧键校验严格通过后，平滑迁移回填至规范新键，确保后续连接直接命中规范键。
			migrated := prior
			migrated.Host = target
			if migrated.KeyType == "" && keyType != "" {
				migrated.KeyType = keyType
			}
			if migrated.PinnedAt == "" {
				migrated.PinnedAt = core.UTCNowISO()
			}
			if data, mErr := json.Marshal(migrated); mErr == nil {
				if migErr := db.RunWithRetry(ctx, 3, func() error {
					_, e := store.SQL.ExecContext(
						ctx,
						"INSERT INTO system_settings (key,value_json,updated_at) VALUES (?,?,?) ON CONFLICT(key) DO NOTHING",
						key, string(data), core.UTCNowISO(),
					)
					return e
				}); migErr != nil && ctx.Err() == nil {
					log.Printf("[星穹二代] 迁移历史自有主机 SSH 指纹回填规范键告警（目标=%s）：%v", target, migErr)
				}
			}
		}
		return nil
	}
}

// SSHHostKeyAlgorithmLookup 构造按规范化目标查询历史已钉扎公钥算法的回调函数，供 TunnelManager.PreferredHostKeyAlgorithm 挂载。
// 当规范新键尚未回填时，借助上下文中的历史未规范化旧键回退查表，避免过渡期算法漂移。
func SSHHostKeyAlgorithmLookup(store *db.Store) func(ctx context.Context, target string) string {
	return func(ctx context.Context, target string) string {
		if store == nil || store.SQL == nil {
			return ""
		}
		norm, err := colab.NormalizeSSHHostTargetString(target)
		if err != nil {
			return ""
		}
		keys := []string{sshHostPinSettingKey(norm)}
		if legacyTarget := strings.TrimSpace(colab.SSHLegacyHostTargetFromContext(ctx)); legacyTarget != "" && legacyTarget != norm {
			keys = append(keys, sshHostPinSettingKey(legacyTarget))
		}
		for _, k := range keys {
			var raw string
			if qErr := store.Reader().QueryRowContext(ctx, "SELECT value_json FROM system_settings WHERE key=?", k).Scan(&raw); qErr != nil {
				continue
			}
			pin, decErr := decodeSSHHostPin(raw, norm)
			if decErr != nil {
				continue
			}
			if pin.KeyType != "" {
				return pin.KeyType
			}
		}
		return ""
	}
}

// GetSSHHostPin 从主写库查询指定自有 SSH 主机与端口当前已钉扎的指纹与算法信息；尚未钉扎时返回 (nil, nil)；记录损坏时返回包装 ErrSSHHostPinCorrupted 的错误。
func GetSSHHostPin(ctx context.Context, store *db.Store, host string, port int) (*SSHHostPin, error) {
	if store == nil || store.SQL == nil {
		return nil, errors.New("未初始化数据库存储，无法查询 SSH 主机指纹")
	}
	target, err := colab.NormalizeSSHHostTarget(host, port)
	if err != nil {
		return nil, err
	}
	keys := []string{sshHostPinSettingKey(target)}
	if legacy := legacyRawSSHHostPinKey(host, port, target); legacy != "" {
		keys = append(keys, legacy)
	}
	for _, k := range keys {
		var raw string
		qErr := store.SQL.QueryRowContext(ctx, "SELECT value_json FROM system_settings WHERE key=?", k).Scan(&raw)
		if errors.Is(qErr, sql.ErrNoRows) {
			continue
		}
		if qErr != nil {
			return nil, fmt.Errorf("查询 SSH 主机指纹失败: %w", qErr)
		}
		pin, decErr := decodeSSHHostPin(raw, target)
		if decErr != nil {
			return nil, fmt.Errorf("%w: %v", ErrSSHHostPinCorrupted, decErr)
		}
		return &pin, nil
	}
	return nil, nil
}

// ListSSHNodeIDsForHost 查出算力池中全部指向同一规范化 host:port 的自有 SSH 节点编号（去重并排序）。
func ListSSHNodeIDsForHost(ctx context.Context, store *db.Store, host string, port int) ([]string, error) {
	if store == nil || store.SQL == nil {
		return nil, errors.New("未初始化数据库存储，无法查询关联自有 SSH 节点")
	}
	target, err := colab.NormalizeSSHHostTarget(host, port)
	if err != nil {
		return nil, err
	}
	rows, qErr := store.SQL.QueryContext(
		ctx,
		`SELECT id, COALESCE(ssh_host, ''), COALESCE(ssh_port, 22) FROM pool_nodes WHERE LOWER(COALESCE(source_type, '')) = 'ssh'`,
	)
	if qErr != nil {
		return nil, fmt.Errorf("查询关联自有 SSH 节点失败: %w", qErr)
	}
	defer rows.Close()
	seen := make(map[string]struct{})
	ids := make([]string, 0)
	for rows.Next() {
		var id, h string
		var p int
		if sErr := rows.Scan(&id, &h, &p); sErr != nil {
			return nil, fmt.Errorf("读取关联自有 SSH 节点失败: %w", sErr)
		}
		cleanID := strings.TrimSpace(id)
		if cleanID == "" {
			continue
		}
		if norm, nErr := colab.NormalizeSSHHostTarget(h, p); nErr == nil && norm == target {
			if _, ok := seen[cleanID]; !ok {
				seen[cleanID] = struct{}{}
				ids = append(ids, cleanID)
			}
		}
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, fmt.Errorf("遍历关联自有 SSH 节点失败: %w", rErr)
	}
	sort.Strings(ids)
	return ids, nil
}

// ResetSSHHostPin 显式清除指定自有 SSH 主机与端口的已钉扎指纹（含兼容历史未规范化键），返回是否实际清除了记录。
// 清除后下次建立 SSH 连接时将重新执行首次信任钉扎，供管理员在重装系统或密钥轮换核实后使用。
func ResetSSHHostPin(ctx context.Context, store *db.Store, host string, port int) (bool, error) {
	if store == nil || store.SQL == nil {
		return false, errors.New("未初始化数据库存储，无法重置 SSH 主机指纹")
	}
	target, err := colab.NormalizeSSHHostTarget(host, port)
	if err != nil {
		return false, err
	}
	keys := []string{sshHostPinSettingKey(target)}
	if legacy := legacyRawSSHHostPinKey(host, port, target); legacy != "" {
		keys = append(keys, legacy)
	}
	var totalDeleted int64
	err = db.RunWithRetry(ctx, 3, func() error {
		totalDeleted = 0
		for _, k := range keys {
			res, e := store.SQL.ExecContext(ctx, "DELETE FROM system_settings WHERE key=?", k)
			if e != nil {
				return e
			}
			if n, aErr := res.RowsAffected(); aErr == nil {
				totalDeleted += n
			}
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("重置 SSH 主机指纹失败: %w", err)
	}
	return totalDeleted > 0, nil
}

// DeleteSSHHostPinForHost 在删除或修改自有 SSH 节点地址后于单事务内按需原子清理旧主机指纹：
// 若算力池中仍有其他自有 SSH 节点指向同一规范化主机与端口，则保留共享指纹并安全返回 (false, nil)；否则同事务执行清理，消除先查后删竞态。
func DeleteSSHHostPinForHost(ctx context.Context, store *db.Store, host string, port int) (bool, error) {
	if store == nil || store.SQL == nil {
		return false, errors.New("未初始化数据库存储，无法清理 SSH 主机指纹")
	}
	target, err := colab.NormalizeSSHHostTarget(host, port)
	if err != nil {
		return false, err
	}
	keys := []string{sshHostPinSettingKey(target)}
	if legacy := legacyRawSSHHostPinKey(host, port, target); legacy != "" {
		keys = append(keys, legacy)
	}
	var totalDeleted int64
	err = db.RunWithRetry(ctx, 3, func() error {
		totalDeleted = 0
		tx, txErr := store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		rows, qErr := tx.QueryContext(
			ctx,
			`SELECT COALESCE(ssh_host, ''), COALESCE(ssh_port, 22) FROM pool_nodes WHERE LOWER(COALESCE(source_type, '')) = 'ssh'`,
		)
		if qErr != nil {
			return fmt.Errorf("查询关联自有 SSH 节点失败: %w", qErr)
		}
		referenced := false
		for rows.Next() {
			var h string
			var p int
			if sErr := rows.Scan(&h, &p); sErr != nil {
				_ = rows.Close()
				return fmt.Errorf("读取关联自有 SSH 节点失败: %w", sErr)
			}
			if norm, nErr := colab.NormalizeSSHHostTarget(h, p); nErr == nil && norm == target {
				referenced = true
				break
			}
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return fmt.Errorf("遍历关联自有 SSH 节点失败: %w", rErr)
		}
		_ = rows.Close()
		if referenced {
			return tx.Commit()
		}
		for _, k := range keys {
			res, e := tx.ExecContext(ctx, "DELETE FROM system_settings WHERE key=?", k)
			if e != nil {
				return e
			}
			if n, aErr := res.RowsAffected(); aErr == nil {
				totalDeleted += n
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return false, fmt.Errorf("清理 SSH 主机指纹失败: %w", err)
	}
	return totalDeleted > 0, nil
}
