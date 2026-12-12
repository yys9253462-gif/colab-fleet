package accounts

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestTransferInvalidBatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*transferBatch)
	}{
		{"余额高于发放", func(b *transferBatch) { b.RemainingCU = 88 }},
		{"过期时间无效", func(b *transferBatch) { b.ExpiresAt = "无法辨认" }},
		{"发放时间无效", func(b *transferBatch) { b.GrantedAt = "无法辨认" }},
		{"时间倒置", func(b *transferBatch) { b.ExpiresAt = "1999-01-02T00:00:00Z" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, _, _ := qaTransferEnv(t)
			qaTransferCreate(t, src, "compute", 20, nil)
			in := qaTransferExport(t, src)
			var env transferEnvelope
			qaTransferCheck(t, json.Unmarshal([]byte(in.Bundle), &env))
			tc.change(&env.Payload.Accounts[0].Batches[0])
			raw, err := json.Marshal(env)
			qaTransferCheck(t, err)
			dst, store, _ := qaTransferEnv(t)
			res, err := dst.ImportCredentials(t.Context(), CredentialImportInput{Bundle: string(raw)}, "test")
			qaTransferCheck(t, err)
			var n int
			qaTransferCheck(t, store.SQL.QueryRow("SELECT COUNT(*) FROM accounts").Scan(&n))
			if res.Failed != 1 || res.Created != 0 || n != 0 {
				t.Errorf("异常批次仍被导入，新增 %d、失败 %d，落库 %d", res.Created, res.Failed, n)
			}
		})
	}
}

func TestTransferEmptyPayload(t *testing.T) {
	svc, _, _ := qaTransferEnv(t)
	for _, p := range []transferPayload{{}, {Accounts: []transferAccount{}}} {
		raw, err := plainTransfer(p, svc.now())
		qaTransferCheck(t, err)
		if _, err = svc.ImportCredentials(t.Context(), CredentialImportInput{Bundle: string(raw)}, "test"); !errors.Is(err, ErrInvalidInput) {
			t.Error("空账号包应提示无效输入")
		}
	}
}
