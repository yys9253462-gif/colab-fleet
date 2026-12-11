package ledger

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 只核对临时库中的两个演练地址，整个用例不解析域名或投递通知。
const (
	renameFixtureA = "https://notice.example.invalid/demo/channel-a"
	renameFixtureB = "https://notice.example.invalid/demo/channel-b"
)

func webhookSettingsView(t *testing.T, e *ledgerTestEnv, method string, items []WebhookItem) []WebhookItem {
	t.Helper()
	var body any
	if method == http.MethodPatch {
		body = map[string]any{"webhooks": items}
	}
	res := e.doJSON(t, method, "/api/settings", body, true)
	if res.Code != http.StatusOK {
		t.Fatalf("%s 告警配置应成功，实际 HTTP %d", method, res.Code)
	}
	var view SystemSettingsOut
	if err := json.Unmarshal(res.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	for _, item := range view.Webhooks {
		if item.URL != MaskWebhookURL(renameFixtureA) {
			t.Fatal("设置回执应仅展示脱敏地址")
		}
	}
	return view.Webhooks
}

func TestRenameNewWebhookKeepsSubmittedAddress(t *testing.T) {
	e := newLedgerTestEnv(t)
	// 与设置页相同：新建时没有通道编号，重新打开时只有展示用地址。
	webhookSettingsView(t, e, http.MethodPatch, []WebhookItem{
		{Name: "提醒甲", Channel: "generic", Enabled: true, URL: renameFixtureA},
	})
	loaded := webhookSettingsView(t, e, http.MethodGet, nil)
	if len(loaded) != 1 {
		t.Fatal("未读取到新增的演练通道")
	}
	loaded[0].Name = "提醒甲改名"
	webhookSettingsView(t, e, http.MethodPatch, loaded)
	actual, err := e.svc.GetDecryptedWebhooks(t.Context())
	if err != nil || len(actual) != 1 || actual[0].Name != "提醒甲改名" || actual[0].URL != renameFixtureA {
		t.Error("保存新名称后，服务端不再持有原通道的完整演练地址")
	}
}

func TestRenameAndReorderLegacyWebhooksPreserveDestination(t *testing.T) {
	for _, format := range []string{"原有加密地址", "旧版地址字段"} {
		t.Run(format, func(t *testing.T) {
			e := newLedgerTestEnv(t)
			var legacy []storedWebhookItem
			for _, address := range []string{renameFixtureA, renameFixtureB} {
				// 两个无编号通道有相同名称、相同域名和相同脱敏结果。
				item := storedWebhookItem{Name: "同名提醒", Channel: "generic", Enabled: true}
				if format == "原有加密地址" {
					encrypted, err := e.vault.Encrypt(address)
					if err != nil {
						t.Fatal("准备临时库演练数据失败")
					}
					item.URLEncrypted = encrypted
					item.URLMasked = MaskWebhookURL(address)
				} else {
					item.URL = address
				}
				legacy = append(legacy, item)
			}
			data, err := json.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			_, err = e.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at)
				VALUES('webhooks',?,'') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`, string(data))
			if err != nil {
				t.Fatal("准备旧格式通道记录失败")
			}
			loaded := webhookSettingsView(t, e, http.MethodGet, nil)
			again := webhookSettingsView(t, e, http.MethodGet, nil)
			if len(loaded) != 2 || len(again) != 2 {
				t.Fatal("两条旧记录未完整显示")
			}
			if strings.TrimSpace(loaded[0].ID) == "" || strings.TrimSpace(loaded[1].ID) == "" ||
				loaded[0].ID == loaded[1].ID || loaded[0].ID != again[0].ID || loaded[1].ID != again[1].ID {
				t.Error("同名、同掩码的旧通道应能在连续两次读取间稳定区分")
			}
			aID, bID := loaded[0].ID, loaded[1].ID
			// 尚未提交新格式。让另一个服务在旧数组物理顺序改变后读取同一份库。
			legacy[0], legacy[1] = legacy[1], legacy[0]
			reordered, err := json.Marshal(legacy)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.SQL.ExecContext(t.Context(), "UPDATE system_settings SET value_json=? WHERE key='webhooks'", string(reordered)); err != nil {
				t.Fatal(err)
			}
			other := NewService(e.store, e.vault, e.svc.settings)
			second, err := other.GetSettings(t.Context())
			if err != nil || len(second.Webhooks) != 2 || second.Webhooks[0].ID != bID || second.Webhooks[1].ID != aID {
				t.Error("同库另一实例读取倒序的历史记录后，编号没有跟随原通道")
			}
			loaded[0].Name = "原甲改名"
			loaded[1].Name = "原乙改名"
			loaded[0], loaded[1] = loaded[1], loaded[0]
			saved := webhookSettingsView(t, e, http.MethodPatch, loaded)
			reread := webhookSettingsView(t, e, http.MethodGet, nil)
			for _, rows := range [][]WebhookItem{saved, reread} {
				if len(rows) != 2 || rows[0].ID != bID || rows[1].ID != aID {
					t.Error("重排后通道编号未随原通道保存")
				}
			}
			actual, err := e.svc.GetDecryptedWebhooks(t.Context())
			if err != nil || len(actual) != 2 {
				t.Fatal("未得到两条已保存的演练通道")
			}
			if actual[0].Name != "原乙改名" || actual[0].URL != renameFixtureB ||
				actual[1].Name != "原甲改名" || actual[1].URL != renameFixtureA {
				t.Error("同名旧通道改名并重排后，目的地址被替换或相互串用")
			}
		})
	}
}

func TestStaleMaskedWebhookCannotRestoreRemovedChannel(t *testing.T) {
	for _, removedName := range []string{"另一个名称", "同名提醒"} {
		t.Run(removedName, func(t *testing.T) {
			e := newLedgerTestEnv(t)
			webhookSettingsView(t, e, http.MethodPatch, []WebhookItem{
				{ID: "kept", Name: "同名提醒", URL: renameFixtureA, Enabled: true},
				{ID: "gone", Name: removedName, URL: renameFixtureB, Enabled: true},
			})
			stale := webhookSettingsView(t, e, http.MethodGet, nil)
			if len(stale) != 2 {
				t.Fatal("准备旧弹窗记录失败")
			}
			// 另一个页面删除第二项，并同时停用第一项；旧弹窗还留有两个脱敏视图。
			keep := stale[0]
			keep.Enabled = false
			webhookSettingsView(t, e, http.MethodPatch, []WebhookItem{keep})
			stale[1].Channel = "generic"
			rejected := e.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"webhooks": stale}, true)
			if rejected.Code != http.StatusBadRequest && rejected.Code != http.StatusConflict {
				t.Errorf("已删除目标只剩展示地址，旧弹窗保存应被明确拒绝，实际 HTTP %d", rejected.Code)
			}
			var reason struct{ Detail string }
			if err := json.Unmarshal(rejected.Body.Bytes(), &reason); err != nil || strings.TrimSpace(reason.Detail) == "" {
				t.Error("拒绝旧弹窗后应给予可见的错误说明")
			}
			actual, err := e.svc.GetDecryptedWebhooks(t.Context())
			if err != nil || len(actual) != 1 || actual[0].ID != keep.ID || actual[0].URL != renameFixtureA || actual[0].Enabled {
				t.Error("拒绝旧弹窗必须保留其他通道最新开关和原地址，不能复活已删除通道")
			}
		})
	}
}

func TestWebhookStorageErrorsAreNotEmptyLists(t *testing.T) {
	t.Run("没有配置仍是合法空列表", func(t *testing.T) {
		e := newLedgerTestEnv(t)
		rows, err := e.svc.GetDecryptedWebhooks(t.Context())
		if err != nil || len(rows) != 0 {
			t.Fatal("没有通道配置时应正常返回空列表")
		}
		res := e.doJSON(t, http.MethodGet, "/api/settings", nil, true)
		var body struct {
			Webhooks json.RawMessage `json:"webhooks"`
		}
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &body) != nil || string(body.Webhooks) != "[]" {
			t.Error("没有配置通道时公开设置应返回空数组")
		}
	})
	t.Run("查询失败", func(t *testing.T) {
		e := newLedgerTestEnv(t)
		if _, err := e.store.SQL.ExecContext(t.Context(), "ALTER TABLE system_settings RENAME TO fixture_unavailable_settings"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.GetDecryptedWebhooks(t.Context()); err == nil {
			t.Error("数据库读取失败被报告为没有通道")
		}
		if res := e.doJSON(t, http.MethodGet, "/api/settings", nil, true); res.Code != http.StatusInternalServerError {
			t.Errorf("设置表不可读时应返回 500，实际 %d", res.Code)
		}
		// 使用这个临时库的测试表注入实际 SQL 行扫描错误：站名可写，但构造设置回执会失败。
		if _, err := e.store.SQL.Exec("CREATE TABLE system_settings (key TEXT NOT NULL, value_json TEXT, updated_at TEXT NOT NULL, CONSTRAINT fixture_scan_pk PRIMARY KEY(key))"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec("INSERT INTO system_settings(key,value_json,updated_at) VALUES('fixture_unreadable',NULL,'')"); err != nil {
			t.Fatal(err)
		}
		res := e.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"site_title": "不应提交"}, true)
		var written int
		if err := e.store.Reader().QueryRow("SELECT COUNT(*) FROM system_settings WHERE key='site_title'").Scan(&written); err != nil {
			t.Fatal(err)
		}
		if res.Code != http.StatusInternalServerError || written != 0 {
			t.Errorf("SQL 读取失败须回滚，实际 HTTP %d、写入行数 %d", res.Code, written)
		}
	})
	t.Run("损坏配置不能被普通保存覆盖", func(t *testing.T) {
		e := newLedgerTestEnv(t)
		const damaged = "{"
		const oldTitle = "原演练站点"
		if res := e.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"site_title": oldTitle}, true); res.Code != http.StatusOK {
			t.Fatalf("准备站名失败：HTTP %d", res.Code)
		}
		if _, err := e.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at)
			VALUES('webhooks',?,'') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`, damaged); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.GetDecryptedWebhooks(t.Context()); err == nil {
			t.Error("损坏的已存通道列表被报告为零通道")
		}
		rejected := e.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{
			"webhooks": []WebhookItem{{Name: "新建演练", URL: renameFixtureA, Enabled: true}},
		}, true)
		if rejected.Code != http.StatusInternalServerError {
			t.Errorf("普通保存应报告已有配置不可读，实际 HTTP %d", rejected.Code)
		}
		// 其他设置仍可查看及保存，回执明确区分损坏的告警分节与合法空数组。
		checkView := func(method, title string, payload any) {
			t.Helper()
			res := e.doJSON(t, method, "/api/settings", payload, true)
			if res.Code != http.StatusOK {
				t.Errorf("告警分节损坏时普通设置 %s 应成功，实际 HTTP %d", method, res.Code)
				return
			}
			var body struct {
				Title    string          `json:"site_title"`
				Webhooks json.RawMessage `json:"webhooks"`
			}
			if json.Unmarshal(res.Body.Bytes(), &body) != nil || body.Title != title || string(body.Webhooks) != "null" {
				t.Errorf("普通设置 %s 应保留正确站名并显式返回 webhooks:null", method)
			}
		}
		checkView(http.MethodGet, oldTitle, nil)
		checkView(http.MethodPatch, "新演练站点", map[string]any{"site_title": "新演练站点"})
		checkView(http.MethodGet, "新演练站点", nil)
		var after string
		if err := e.store.Reader().QueryRowContext(t.Context(), "SELECT value_json FROM system_settings WHERE key='webhooks'").Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != damaged {
			t.Error("普通保存覆盖了先前尚未恢复的配置")
		}
	})
}

func TestWebhookPatchRechecksDeletionAtWrite(t *testing.T) {
	e := newLedgerTestEnv(t)
	stale := webhookSettingsView(t, e, http.MethodPatch, []WebhookItem{
		{ID: "keep", Name: "保留", URL: renameFixtureA, Enabled: true},
		{ID: "remove", Name: "移除", URL: renameFixtureB, Enabled: true},
	})
	other := NewService(e.store, e.vault, e.svc.settings)
	deleted := false
	e.svc.SetNowFunc(func() time.Time {
		if !deleted {
			deleted = true
			keep := []WebhookItem{stale[0]}
			keep[0].Enabled = false
			if _, err := other.UpdateSettings(t.Context(), UpdateSettingsRequest{Webhooks: &keep}, "另一演练实例"); err != nil {
				t.Fatal("另一实例未能提交删除")
			}
		}
		return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	})
	res := e.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"webhooks": stale}, true)
	if !deleted || (res.Code != http.StatusBadRequest && res.Code != http.StatusConflict) {
		t.Fatalf("另一实例已先删除，旧表单返回 HTTP %d", res.Code)
	}
	current, err := other.GetDecryptedWebhooks(t.Context())
	if err != nil || len(current) != 1 || current[0].ID != "keep" || current[0].URL != renameFixtureA || current[0].Enabled {
		t.Error("已提交的删除或启停状态被旧保存覆盖")
	}
}

func TestLegacyWebhookClientUsesOnlyUnambiguousDestination(t *testing.T) {
	e := newLedgerTestEnv(t)
	items := webhookSettingsView(t, e, http.MethodPatch, []WebhookItem{{Name: "一个通道", URL: renameFixtureA, Enabled: true}})
	id := items[0].ID
	items[0].ID = ""
	items[0].Enabled = false
	saved := webhookSettingsView(t, e, http.MethodPatch, items)
	if id == "" || saved[0].ID != id || saved[0].Enabled {
		t.Error("无编号客户端修改唯一同名通道时未保留原编号和开关")
	}
	duplicate := append(saved, WebhookItem{Name: "一个通道", URL: renameFixtureB, Enabled: true})
	saved = webhookSettingsView(t, e, http.MethodPatch, duplicate)
	saved[0].ID = ""
	res := e.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"webhooks": saved}, true)
	if res.Code != http.StatusBadRequest && res.Code != http.StatusConflict {
		t.Errorf("无编号同名同掩码的输入无法辨别，应明确拒绝；HTTP %d", res.Code)
	}
}

func TestIdenticalLegacyWebhookCopiesAndMissingVault(t *testing.T) {
	e := newLedgerTestEnv(t)
	item := storedWebhookItem{Name: "旧通道", Enabled: true, URL: renameFixtureA}
	raw, err := json.Marshal([]storedWebhookItem{item, item})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at) VALUES('webhooks',?,'')
		ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`, string(raw)); err != nil {
		t.Fatal(err)
	}
	loaded := webhookSettingsView(t, e, http.MethodGet, nil)
	if len(loaded) != 2 || loaded[0].ID == "" || loaded[0].ID == loaded[1].ID {
		t.Fatal("完全相同的旧副本没有独立编号")
	}
	noVault := NewService(e.store, nil, e.svc.settings)
	onlyView, err := noVault.GetSettings(t.Context())
	if err != nil || len(onlyView.Webhooks) != 2 || onlyView.Webhooks[0].URL != MaskWebhookURL(renameFixtureA) {
		t.Error("缺少保险箱时仍应可读取旧地址的脱敏展示")
	}
}
