package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// driveMounts 每张卡最多一个进行中的谷歌云盘挂载授权。
type driveMounts struct {
	mu sync.Mutex
	m  map[string]*colab.DriveMount
}

var nodeDriveMounts = &driveMounts{m: map[string]*colab.DriveMount{}}

// BeginDriveMount 用该卡所属账号的官方 CLI 启动 `colab drivemount`，返回谷歌授权链接。
func (b *colabRuntimeBridge) BeginDriveMount(ctx context.Context, nodeID string) (string, error) {
	nodeDriveMounts.mu.Lock()
	if cur := nodeDriveMounts.m[nodeID]; cur != nil {
		if time.Since(cur.Started) < 10*time.Minute && cur.AuthURL != "" {
			nodeDriveMounts.mu.Unlock()
			return cur.AuthURL, nil
		}
		cur.Close()
		delete(nodeDriveMounts.m, nodeID)
	}
	nodeDriveMounts.mu.Unlock()
	var accountID, session string
	if err := b.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(account_id, ''), COALESCE(cli_session_name, '') FROM pool_nodes WHERE id = ?`, nodeID).Scan(&accountID, &session); err != nil {
		return "", errors.New("找不到这张卡")
	}
	if accountID == "" || session == "" {
		return "", errors.New("这张卡不是通过官方命令行授权开的卡，无法挂载谷歌云盘")
	}
	cli, err := b.accountCLI(ctx, accountID)
	if err != nil {
		return "", fmt.Errorf("加载账号命令行环境失败：%w", err)
	}
	m, err := cli.StartDriveMount(session, "/content/drive")
	if err != nil {
		return "", err
	}
	if m.AuthURL == "" {
		return "", nil
	}
	nodeDriveMounts.mu.Lock()
	nodeDriveMounts.m[nodeID] = m
	nodeDriveMounts.mu.Unlock()
	return m.AuthURL, nil
}

// FinishDriveMount 用户授权后通知 CLI 继续。
func (b *colabRuntimeBridge) FinishDriveMount(ctx context.Context, nodeID string) error {
	nodeDriveMounts.mu.Lock()
	m := nodeDriveMounts.m[nodeID]
	delete(nodeDriveMounts.m, nodeID)
	nodeDriveMounts.mu.Unlock()
	if m == nil {
		return errors.New("没有进行中的云盘授权，请重新点「挂载谷歌云盘」")
	}
	defer m.Close()
	return m.Continue(2 * time.Minute)
}

// PushVoiceLora 把服务器保存的训练音色推送到节点。
func (b *colabRuntimeBridge) PushVoiceLora(ctx context.Context, nodeID, voiceID, localDir string) error {
	entries, err := os.ReadDir(localDir)
	if err != nil {
		return err
	}
	// 小文件（配置）先传、主权重最后传：节点以主权重文件存在作为「已就绪」的判断
	sort.Slice(entries, func(i, j int) bool {
		ii, _ := entries[i].Info()
		jj, _ := entries[j].Info()
		return ii != nil && jj != nil && ii.Size() < jj.Size()
	})
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		name := e.Name()
		f, err := os.Open(filepath.Join(localDir, name))
		if err != nil {
			return err
		}
		err = b.UploadToNode(ctx, nodeID, "/tmp/nexus_voice_loras/"+voiceID+"/"+name, f)
		_ = f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// voiceRegistryAdapter 把 gateway.Service 适配为训练服务需要的音色库接口。
type voiceRegistryAdapter struct{ gw *gateway.Service }

func (a voiceRegistryAdapter) ValidateVoiceName(ctx context.Context, name string) (string, error) {
	n, err := a.gw.ValidateVoiceName(ctx, name)
	if err != nil {
		return "", errors.New(strings.TrimPrefix(err.Error(), gateway.ErrInvalidRequest.Error()+": "))
	}
	return n, nil
}

func (a voiceRegistryAdapter) RegisterTrainedVoice(ctx context.Context, id, name, note, model string, sample []byte) (training.VoiceProfileRef, error) {
	v, err := a.gw.RegisterTrainedVoice(ctx, id, name, note, model, sample)
	return training.VoiceProfileRef{ID: v.ID, Name: v.Name}, err
}

func (a voiceRegistryAdapter) VoiceLoraDir(voiceID string) string { return a.gw.VoiceLoraDir(voiceID) }
