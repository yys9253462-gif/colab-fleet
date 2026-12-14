package proxies

import (
	"context"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"testing"
)

func TestR35DirectPolicy(t *testing.T) {
	d, err := new(Service).DialNodeByID(t.Context(), "direct")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = d.DialContext(ctx, "tcp", "metadata.nic.google:443")
	if !errors.Is(err, colab.ErrProxyAddressBlocked) {
		t.Fatalf("未在拨号前拒绝保留主机 %T", err)
	}
}
