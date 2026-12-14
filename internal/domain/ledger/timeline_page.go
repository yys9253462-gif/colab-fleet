package ledger

import (
	"cmp"
	"container/heap"
	"context"
	"database/sql"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// 堆顶是当前页及前缀中最早的一项，相同 UTC 瞬间按 id 逆序。
type pageKey struct{ id, stamp string }
type pageHeap []pageKey

func (q pageHeap) Len() int           { return len(q) }
func (q pageHeap) Less(i, j int) bool { return comparePageKey(q[i], q[j]) < 0 }
func (q pageHeap) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *pageHeap) Push(x any)        { *q = append(*q, x.(pageKey)) }
func (q *pageHeap) Pop() any          { v := *q; item := v[len(v)-1]; *q = v[:len(v)-1]; return item }
func comparePageKey(a, b pageKey) int {
	return cmp.Or(cmp.Compare(a.stamp, b.stamp), cmp.Compare(a.id, b.id))
}

// 标准行只取前 offset+limit 个索引键，其他时间只读取编号和时间，不加载页外详情。
// 表名、字段和条件均由内部常量构造，用户值始终通过参数绑定。
func (s *Service) precisePage(ctx context.Context, r ledgerReader, table, fields string, base []string, args []any, now time.Time, days, limit, offset int) (*sql.Rows, int, error) {
	prefix := math.MaxInt
	if offset <= math.MaxInt-limit {
		prefix = offset + limit
	}
	var start, end time.Time
	where := " WHERE "
	if len(base) > 0 {
		where += strings.Join(base, " AND ") + " AND "
	}
	canonical := where + utcTimelineIsCanonicalSQL
	standardArgs := slices.Clone(args)
	if days > 0 {
		start, end = UTCDayWindow(now, days)
		canonical += " AND " + utcTimelineWindowSQL
		standardArgs = append(standardArgs, start.Format(time.DateOnly), end.Format(time.DateOnly))
	}
	var total int
	if err := r.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+canonical, standardArgs...).Scan(&total); err != nil {
		return nil, 0, err
	}
	var top pageHeap
	read := func(clause string, params []any, standard bool) error {
		rows, err := r.QueryContext(ctx, "SELECT id,created_at FROM "+table+clause, params...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var k pageKey
			if err := rows.Scan(&k.id, &k.stamp); err != nil {
				return err
			}
			if !standard {
				if days > 0 {
					if _, ok := inUTCTimelineWindow(k.stamp, start, end); !ok {
						continue
					}
				}
				total++
			}
			k.stamp = timelineSortKey(k.stamp)
			if len(top) < prefix {
				heap.Push(&top, k)
			} else if comparePageKey(k, top[0]) > 0 {
				top[0] = k
				heap.Fix(&top, 0)
			}
		}
		return rows.Err()
	}
	if err := read(canonical+" ORDER BY "+s.timelineOrderSQL()+" LIMIT ?", append(standardArgs, prefix), true); err != nil {
		return nil, 0, err
	}
	if err := read(where+"NOT "+utcTimelineIsCanonicalSQL, args, false); err != nil {
		return nil, 0, err
	}
	if offset >= len(top) {
		rows, err := r.QueryContext(ctx, "SELECT "+fields+" FROM "+table+" WHERE 1=0")
		return rows, total, err
	}
	slices.SortFunc(top, func(a, b pageKey) int { return comparePageKey(b, a) })
	var values []string
	var ids []any
	for i, k := range top[offset:] {
		values = append(values, "(CAST(? AS TEXT),"+strconv.Itoa(i)+")")
		ids = append(ids, k.id)
	}
	rows, err := r.QueryContext(ctx, "WITH page(row_key,ordinal) AS (VALUES "+strings.Join(values, ",")+") SELECT "+fields+" FROM page JOIN "+table+" ON id=page.row_key ORDER BY page.ordinal", ids...)
	return rows, total, err
}
