package core

import (
	"testing"
	"time"
)

func TestS54S53P266ParseUTCTimestampTwoDigitOffset(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Time
	}{
		{
			name: "PostgreSQL 零偏移两位时区",
			raw:  "2026-12-17 08:30:00+00",
			want: time.Date(2026, 12, 17, 8, 30, 0, 0, time.UTC),
		},
		{
			name: "PostgreSQL 微秒加两位正时区",
			raw:  "2026-12-17 16:30:00.123456+08",
			want: time.Date(2026, 12, 17, 8, 30, 0, 123456000, time.UTC),
		},
		{
			name: "ISO T 分隔加两位负时区",
			raw:  "2026-12-17T03:30:00-05",
			want: time.Date(2026, 12, 17, 8, 30, 0, 0, time.UTC),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseUTCTimestamp(tc.raw)
			if !ok {
				t.Fatalf("ParseUTCTimestamp(%q) 应成功解析两位时区时间戳，实际返回 ok=false", tc.raw)
			}
			if !got.Equal(tc.want) {
				t.Fatalf("ParseUTCTimestamp(%q) = %s, want %s", tc.raw, got.Format(time.RFC3339Nano), tc.want.Format(time.RFC3339Nano))
			}
		})
	}
}
