package auth

import (
	"context"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type streamTicketEntry struct {
	purpose     string
	expiresAt   time.Time
	sessionHash string
}

// evictTicketsBySessionHash 清理指定会话（或除指定会话外其余全部会话）的短时流票据：
// keepOnly=false 仅清目标会话票据；keepOnly=true 清除除目标外其余全部会话票据。
// 多副本 PostgreSQL 模式下同步清理共享表 control_stream_tickets 中对应的未过期票据。
func (s *Service) evictTicketsBySessionHash(targetHash string, keepOnly bool) {
	if s.shared() {
		if keepOnly {
			if targetHash == "" {
				s.editLimits("DELETE FROM control_stream_tickets")
			} else {
				s.editLimits("DELETE FROM control_stream_tickets WHERE session_hash <> ?", targetHash)
			}
		} else if targetHash != "" {
			s.editLimits("DELETE FROM control_stream_tickets WHERE session_hash = ?", targetHash)
		}
	}
	s.ticketMu.Lock()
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

// IssueStreamTicket 签发 30 秒有效、仅可原子单次消费的一次性流票据。
func (s *Service) IssueStreamTicket(purpose, sessionToken string) (ticket string, expiresAt string, ttlSec int, err error) {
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
		if e := s.storeTicket(raw, clean, sessionToken, now, exp); e != nil {
			return "", "", 0, e
		}
		return raw, exp.Format(time.RFC3339), int(streamTicketTTL.Seconds()), nil
	}

	s.ticketMu.Lock()
	s.pruneTicketsLocked(now)
	s.tickets[core.HashToken(raw)] = streamTicketEntry{
		purpose:     clean,
		expiresAt:   exp,
		sessionHash: core.HashToken(sessionToken),
	}
	s.ticketMu.Unlock()

	return raw, exp.Format("2006-01-02T15:04:05Z"), int(streamTicketTTL.Seconds()), nil
}

// ConsumeStreamTicket 原子校验并单次销毁短时流票据。
func (s *Service) ConsumeStreamTicket(ctx context.Context, rawTicket, expectedPurpose string) bool {
	_, valid := s.ConsumeStreamTicketSession(ctx, rawTicket, expectedPurpose)
	return valid
}

// ConsumeStreamTicketSession 原子取出票据所属会话，再复核其是否仍有效。
func (s *Service) ConsumeStreamTicketSession(ctx context.Context, rawTicket, expectedPurpose string) (string, bool) {
	clean := strings.TrimSpace(rawTicket)
	if !strings.HasPrefix(clean, "nxt_") {
		return "", false
	}
	hash := core.HashToken(clean)
	var entry streamTicketEntry
	if s.shared() {
		var exp int64
		if err := s.store.SQL.QueryRowContext(ctx, "DELETE FROM control_stream_tickets WHERE ticket_hash=? RETURNING session_hash,purpose,expires_ms", hash).Scan(&entry.sessionHash, &entry.purpose, &exp); err != nil {
			return "", false
		}
		entry.expiresAt = time.UnixMilli(exp)
	} else {
		s.ticketMu.Lock()
		entry = s.tickets[hash]
		delete(s.tickets, hash)
		s.ticketMu.Unlock()
	}
	if !entry.expiresAt.After(time.Now()) || expectedPurpose != "" && entry.purpose != expectedPurpose {
		return "", false
	}
	valid, err := s.verifySessionHash(ctx, entry.sessionHash)
	if !valid || err != nil {
		return "", false
	}
	return entry.sessionHash, true
}

// ResetStreamTickets 清空待消费流票据。
func (s *Service) ResetStreamTickets() {
	if s.shared() {
		s.editLimits("DELETE FROM control_stream_tickets")
	}
	s.ticketMu.Lock()
	clear(s.tickets)
	s.ticketMu.Unlock()
}

func (s *Service) pruneTicketsLocked(now time.Time) {
	for k, v := range s.tickets {
		if !v.expiresAt.After(now) {
			delete(s.tickets, k)
		}
	}
	if len(s.tickets) > streamTicketMaxItems {
		clear(s.tickets)
	}
}
