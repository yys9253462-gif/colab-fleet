package colab

import (
	"net/netip"
	"os"
	"strings"
	"testing"
)

func TestAuditSSHHostPolicy(t *testing.T) {
	for _, raw := range []string{"64:ff9b::1", "2002::1", "2001::abcd"} {
		if validateSSHAddrAllowed(netip.MustParseAddr(raw), false) == nil {
			t.Error("未排除特殊过渡网段")
		}
	}
	src, err := os.ReadFile("ssh_direct.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "ssh.InsecureIgnoreHostKey()") {
		t.Error("直连用户主机应校验受信指纹")
	}
}
