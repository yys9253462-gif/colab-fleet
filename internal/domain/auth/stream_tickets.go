package auth

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type streamTicketEntry struct {
	purpose     string
	expiresAt   time.Time
	sessionHash string
}

// evictMemoryTicketsBySessionHash 仅清理本进程内存中的短时流票据，并推进吊销代际版本号防瞬时库错回填旧票据：
// keepOnly=false 仅清目标会话票据；keepOnly=true 清除除目标外其余全部会话票据。
func (s *Service) evictMemoryTicketsBySessionHash(targetHash string, keepOnly bool) {
	s.ticketMu.Lock()
	s.ticketRevokeEpoch++
	for k, entry := range s.tickets {
		if keepOnly {
			if entry.sessionHash != targetHash {
				delete(s.tickets, k)
			}
		} else {
			if entry.sessionHash == targetHash {
				delete(s.tickets, k)
			}
		}
	}
	s.ticketMu.Unlock()
}

// clearMemoryStreamTickets 仅清空当前进程内存流票据表（用于改密事务已清共享表后或单机检测到外部恢复），并推进吊销代际版本号。
func (s *Service) clearMemoryStreamTickets() {
	s.ticketMu.Lock()
	s.ticketRevokeEpoch++
	clear(s.tickets)
	s.ticketMu.Unlock()
}

// IssueStreamTicket 签发 30 秒有效、仅可原子单次消费的一次性流票据（兼容既有调用方）。
func (s *Service) IssueStreamTicket(purpose, sessionToken string) (ticket string, expiresAt string, ttlSec int, err error) {
	return s.IssueStreamTicketContext(context.Background(), purpose, sessionToken)
}

// IssueStreamTicketContext 在指定上下文中签发 30 秒有效、仅可原子单次消费的一次性流票据。
// 单机与多副本 PG 均严格执行 2048 活跃票据上限，触顶时返回 ErrStreamTicketLimitReached（HTTP 429），绝不一锅端清空合法票据。
func (s *Service) IssueStreamTicketContext(ctx context.Context, purpose, sessionToken string) (ticket string, expiresAt string, ttlSec int, err error) {
	clean := strings.TrimSpace(purpose)
	if clean == "" {
		clean = "racer_sse"
	}
	if clean != "racer_sse" && clean != "workbench_ws" {
		return "", "", 0, ErrInvalidPurpose
	}
	raw, err := core.GenerateStreamTicket()
	if err != nil {
		return "", "", 0, err
	}
	now := time.Now().UTC()
	exp := now.Add(streamTicketTTL)
	if s.shared() {
		if e := s.storeTicket(ctx, raw, clean, sessionToken, now, exp); e != nil {
			return "", "", 0, e
		}
		return raw, exp.UTC().Format(time.RFC3339), int(streamTicketTTL.Seconds()), nil
	}

	s.ticketMu.Lock()
	s.pruneExpiredTicketsLocked(now)
	if len(s.tickets) >= streamTicketMaxItems {
		s.ticketMu.Unlock()
		return "", "", 0, ErrStreamTicketLimitReached
	}
	s.tickets[core.HashToken(raw)] = streamTicketEntry{
		purpose:     clean,
		expiresAt:   exp,
		sessionHash: core.HashToken(sessionToken),
	}
	s.ticketMu.Unlock()

	return raw, exp.UTC().Format(time.RFC3339), int(streamTicketTTL.Seconds()), nil
}

// ConsumeStreamTicket 原子校验并单次销毁短时流票据。
func (s *Service) ConsumeStreamTicket(ctx context.Context, rawTicket, expectedPurpose string) bool {
	_, valid := s.ConsumeStreamTicketSession(ctx, rawTicket, expectedPurpose)
	return valid
}

// ConsumeStreamTicketSession 原子取出票据所属会话并复核其是否仍有效（兼容旧签名）。
func (s *Service) ConsumeStreamTicketSession(ctx context.Context, rawTicket, expectedPurpose string) (string, bool) {
	sessionHash, valid, err := s.ConsumeStreamTicketSessionWithError(ctx, rawTicket, expectedPurpose)
	if err != nil {
		log.Printf("[星穹二代] 消费实时流票据遇数据库故障（用途=%s）：%v", strings.TrimSpace(expectedPurpose), err)
		return "", false
	}
	return sessionHash, valid
}

// ConsumeStreamTicketSessionWithError 原子校验并单次销毁短时流票据，严格区分无效票据与数据库故障。
// 若核验所属会话期间发生底层数据库故障，会自动回滚/恢复未过期票据并返回错误，避免瞬时抖动误毁合法票据并误报 401。
func (s *Service) ConsumeStreamTicketSessionWithError(ctx context.Context, rawTicket, expectedPurpose string) (string, bool, error) {
	cleanPurpose := strings.TrimSpace(expectedPurpose)
	if cleanPurpose == "" {
		return "", false, nil
	}
	clean := strings.TrimSpace(rawTicket)
	if !strings.HasPrefix(clean, "nxt_") || len(clean) > maxStreamTicketBytes {
		return "", false, nil
	}
	hash := core.HashToken(clean)

	if s.shared() {
		return s.consumeSharedStreamTicket(ctx, hash, cleanPurpose)
	}

	s.ticketMu.Lock()
	entry, exists := s.tickets[hash]
	revokeEpoch := s.ticketRevokeEpoch
	if exists {
		delete(s.tickets, hash)
	}
	s.ticketMu.Unlock()

	if !exists {
		return "", false, nil
	}
	if !entry.expiresAt.After(time.Now()) || entry.purpose != cleanPurpose {
		return "", false, nil
	}
	valid, err := s.verifySessionHash(ctx, entry.sessionHash)
	if err != nil {
		// 数据库瞬时故障时仅在会话吊销代际未变化且票据尚未过期时放回内存，避免已注销会话旧票据占槽。
		if entry.expiresAt.After(time.Now()) {
			s.ticketMu.Lock()
			if s.ticketRevokeEpoch == revokeEpoch {
				if _, occupied := s.tickets[hash]; !occupied && len(s.tickets) < streamTicketMaxItems {
					s.tickets[hash] = entry
				}
			}
			s.ticketMu.Unlock()
		}
		return "", false, err
	}
	if !valid {
		return "", false, nil
	}
	return entry.sessionHash, true, nil
}

func (s *Service) consumeSharedStreamTicket(ctx context.Context, ticketHash, expectedPurpose string) (string, bool, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()

	var sessionHash string
	var valid bool
	err := db.RunWithRetry(opCtx, 3, func() error {
		sessionHash = ""
		valid = false

		tx, txErr := s.store.SQL.BeginTx(opCtx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		var entry streamTicketEntry
		var expMS int64
		scanErr := tx.QueryRowContext(
			opCtx,
			"DELETE FROM control_stream_tickets WHERE ticket_hash = ? RETURNING session_hash, purpose, expires_ms",
			ticketHash,
		).Scan(&entry.sessionHash, &entry.purpose, &expMS)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return nil
		}
		if scanErr != nil {
			return scanErr
		}
		entry.expiresAt = time.UnixMilli(expMS)

		// 过期或跨用途探测时提交删除（防重放与探测），返回无效。
		if !entry.expiresAt.After(time.Now()) || entry.purpose != expectedPurpose {
			return tx.Commit()
		}

		// 在同一事务内复核会话状态：若查库报错则直接回滚，防止数据库瞬时异常误毁合法票据。
		ok, verifyErr := verifySessionHashQuery(opCtx, tx, entry.sessionHash)
		if verifyErr != nil {
			return verifyErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return commitErr
		}
		if ok {
			sessionHash = entry.sessionHash
			valid = true
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return sessionHash, valid, nil
}

// ResetStreamTickets 清空全部待消费流票据（含共享表与本进程内存表）。
func (s *Service) ResetStreamTickets() {
	if s.shared() {
		opCtx, cancel := deriveSharedContext(context.Background())
		defer cancel()
		if err := db.RunWithRetry(opCtx, 3, func() error {
			_, execErr := s.store.SQL.ExecContext(opCtx, "DELETE FROM control_stream_tickets")
			return execErr
		}); err != nil {
			log.Printf("[星穹二代] 清空共享实时流票据表失败：%v", err)
		}
	}
	s.clearMemoryStreamTickets()
}

// pruneExpiredTicketsLocked 仅清理已过期票据，严禁触及上限时破坏性全量清空合法票据。
func (s *Service) pruneExpiredTicketsLocked(now time.Time) {
	for k, v := range s.tickets {
		if !v.expiresAt.After(now) {
			delete(s.tickets, k)
		}
	}
}
