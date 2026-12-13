package colab

import (
	"context"
	"encoding/binary"
	"golang.org/x/net/dns/dnsmessage"
	"io"
	"net"
	"reflect"
	"testing"
)

// 用内部管道返回两个合成地址，不交给系统 DNS 或真实拨号。
func TestSSHRetainsAllValidatedAddresses(t *testing.T) {
	orig := net.DefaultResolver
	defer func() { net.DefaultResolver = orig }()
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() {
			defer b.Close()
			var size [2]byte
			if _, err := io.ReadFull(b, size[:]); err != nil {
				return
			}
			buf := make([]byte, binary.BigEndian.Uint16(size[:]))
			if _, err := io.ReadFull(b, buf); err != nil {
				return
			}
			var q dnsmessage.Message
			if q.Unpack(buf) != nil || len(q.Questions) != 1 {
				return
			}
			q.Header.Response = true
			q.Header.RecursionAvailable = true
			question := q.Questions[0]
			if question.Type == dnsmessage.TypeA {
				for _, n := range []byte{15, 16} {
					q.Answers = append(q.Answers, dnsmessage.Resource{Header: dnsmessage.ResourceHeader{Name: question.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60}, Body: &dnsmessage.AResource{A: [4]byte{192, 0, 2, n}}})
				}
			}
			out, err := q.Pack()
			if err != nil {
				return
			}
			binary.BigEndian.PutUint16(size[:], uint16(len(out)))
			_, _ = b.Write(append(size[:], out...))
		}()
		return a, nil
	}}
	got, err := resolveAndAssertSSHHost(t.Context(), "ssh.example.org", false)
	if err != nil || !reflect.DeepEqual(got, []string{"192.0.2.15", "192.0.2.16"}) {
		t.Fatalf("缺少备用主机地址 %v %v", got, err)
	}
}
