package proxies

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"path/filepath"
	"testing"
)

func TestR33DialerRegion(t *testing.T) {
	st, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := NewService(st, nil)
	if _, e := s.DialNodeByID(t.Context(), ""); e == nil {
		t.Error("空编号不得直连")
	}
	_, err = st.SQL.Exec("INSERT INTO proxy_nodes(subscription_id,id,name,protocol,region_code,config_encrypted,created_at,updated_at) VALUES('sub','x','模拟','http','DE','fixture','','')")
	if err != nil {
		t.Fatal(err)
	}
	old := &RegionDialer{NodeID: "x", RegionCode: "US"}
	if _, e := s.trackCurrentDialer(t.Context(), old, "fixture"); e == nil || !old.IsClosed() {
		t.Error("地区已变化的拨号器应失效")
	}
}
