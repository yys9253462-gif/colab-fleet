package racer

import (
	"slices"
	"sync/atomic"
	"testing"
)

// 收尾时账号已有一条带卡结果，其余未闭合线索仍要逐条核对，查不到的列入 unresolved。
func TestP1R04FinishReviewsChecksRemainingClaims(t *testing.T) {
	winner := &winnerEntry{account: candidateAccount{id: "acc-win"}, res: autoCard("acc-win", "win-ep")}
	t.Run("部分匹配", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{Kind: "cli", Owned: []*AllocateResult{autoCard("acc-r1", "ep1")}}, nil
		}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{Isolated: true, Claims: []ReviewClaim{{Kind: "cli", Name: "a"}, {Kind: "cli", Name: "b"}}}
		c.ready = []reviewOutcome{{id: "acc-r1", cards: []*AllocateResult{autoCard("acc-r1", "ep1")}}}
		_, unresolved, _ := c.finishReviews(t.Context(), winner, nil)
		if !slices.Contains(unresolved, "acc-r1") {
			t.Fatalf("第二条线索未核对：reads=%d unresolved=%v", reads.Load(), unresolved)
		}
	})
	t.Run("已收结果不确定", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{Kind: "cli", Owned: []*AllocateResult{autoCard("acc-r1", "ep1")}, Uncertain: true}, nil
		}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{Isolated: true, Claims: []ReviewClaim{{Kind: "cli", Name: "a"}}}
		c.ready = []reviewOutcome{{id: "acc-r1", cards: []*AllocateResult{autoCard("acc-r1", "ep1")}, uncertain: true}}
		_, unresolved, _ := c.finishReviews(t.Context(), winner, nil)
		if reads.Load() != 1 || !slices.Contains(unresolved, "acc-r1") {
			t.Fatalf("不确定结果未补查：reads=%d unresolved=%v", reads.Load(), unresolved)
		}
	})
	t.Run("已收结果完整匹配不重复读", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{Kind: "cli"}, nil
		}}
		_, c := reviewFixture(t, a)
		c.records["acc-r1"] = &reviewRecord{Isolated: true, Claims: []ReviewClaim{{Kind: "cli", Name: "a"}}}
		c.ready = []reviewOutcome{{id: "acc-r1", cards: []*AllocateResult{autoCard("acc-r1", "ep1")}}}
		_, unresolved, _ := c.finishReviews(t.Context(), winner, nil)
		if reads.Load() != 0 || len(unresolved) != 0 {
			t.Fatalf("reads=%d unresolved=%v", reads.Load(), unresolved)
		}
	})
}
