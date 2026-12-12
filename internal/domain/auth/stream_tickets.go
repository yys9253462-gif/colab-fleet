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

// evictTicketsBySessionHash 清理内存短时流票据：keepOnly=false 仅清目标会话票据；keepOnly=true 清除除目标外其余全部会话票据。
func (s *Service) evictTicketsBySessionHash(targetHash string, keepOnly bool) {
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
	clean := strings.TrimSpace(rawTicket)
	if !strings.HasPrefix(clean, "nxt_") {
		return false
	}
	h := core.HashToken(clean)
	now := time.Now().UTC()

	s.ticketMu.Lock()
	entry, ok := s.tickets[h]
	delete(s.tickets, h)
	s.ticketMu.Unlock()
	if !ok {
		return false
	}
	if !entry.expiresAt.After(now) {
		return false
	}
	if expectedPurpose != "" && entry.purpose != expectedPurpose {
		return false
	}
	valid, err := s.verifySessionHash(ctx, entry.sessionHash)
	return err == nil && valid
}

// ConsumeStreamTicketSession 与 ConsumeStreamTicket 相同，额外返回票据所属会话哈希，供长连接在后续操作前复核会话仍有效。
func (s *Service) ConsumeStreamTicketSession(ctx context.Context, rawTicket, expectedPurpose string) (string, bool) {
	clean := strings.TrimSpace(rawTicket)
	if !strings.HasPrefix(clean, "nxt_") {
		return "", false
	}
	h := core.HashToken(clean)
	s.ticketMu.Lock()
	entry, ok := s.tickets[h]
	s.ticketMu.Unlock()
	if !ok || !s.ConsumeStreamTicket(ctx, clean, expectedPurpose) {
		return "", false
	}
	return entry.sessionHash, true
}

// ResetStreamTickets 清空待消费流票据。
func (s *Service) ResetStreamTickets() {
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
