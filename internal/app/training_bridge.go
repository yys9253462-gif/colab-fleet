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
	mu     sync.Mutex
	m      map[string]*driveMountAttempt
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	jobs   sync.WaitGroup
}

type driveMountAttempt struct {
	ready  chan struct{}
	mount  *colab.DriveMount
	err    error
	expiry *time.Timer
}

// BeginDriveMount 用该卡所属账号的官方 CLI 启动 `colab drivemount`，返回谷歌授权链接。
func (b *colabRuntimeBridge) BeginDriveMount(ctx context.Context, nodeID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	d := &b.driveMounts
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return "", errors.New("服务正在关闭，无法启动云盘授权")
	}
	if d.ctx == nil {
		d.ctx, d.cancel = context.WithCancel(context.Background())
	}
	lifetime := d.ctx
	attempt := d.m[nodeID]
	if attempt != nil && attempt.mount != nil && attempt.mount.Finished() {
		attempt.expiry.Stop()
		attempt = nil
	}
	if attempt == nil {
		if d.m == nil {
			d.m = make(map[string]*driveMountAttempt)
		}
		attempt = &driveMountAttempt{ready: make(chan struct{})}
		d.m[nodeID] = attempt
		d.jobs.Add(1)
		go b.startNodeDriveMount(lifetime, nodeID, attempt)
	}
	d.mu.Unlock()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-lifetime.Done():
		return "", lifetime.Err()
	case <-attempt.ready:
		if attempt.err != nil {
			return "", attempt.err
		}
		return attempt.mount.AuthURL, nil
	}
}

func (b *colabRuntimeBridge) startNodeDriveMount(ctx context.Context, nodeID string, attempt *driveMountAttempt) {
	d := &b.driveMounts
	defer d.jobs.Done()
	mount, err := b.startDriveCLI(ctx, nodeID)
	d.mu.Lock()
	attempt.mount, attempt.err = mount, err
	if d.closed {
		attempt.err = context.Canceled
	} else if err != nil || mount.AuthURL == "" {
		delete(d.m, nodeID)
	} else {
		// 用户关闭网页后也按 CLI 的生命周期释放未完成授权。
		attempt.expiry = time.AfterFunc(time.Until(mount.Started.Add(15*time.Minute)), func() { b.releaseDriveMount(nodeID, attempt) })
	}
	close(attempt.ready)
	d.mu.Unlock()
	if mount != nil {
		<-mount.Done()
	}
}

func (b *colabRuntimeBridge) startDriveCLI(ctx context.Context, nodeID string) (*colab.DriveMount, error) {
	setup, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var accountID, session string
	if err := b.store.Reader().QueryRowContext(setup, `SELECT COALESCE(account_id, ''), COALESCE(cli_session_name, '') FROM pool_nodes WHERE id = ?`, nodeID).Scan(&accountID, &session); err != nil {
		return nil, errors.New("找不到这张卡")
	}
	if accountID == "" || session == "" {
		return nil, errors.New("这张卡不是通过官方命令行授权开的卡，无法挂载谷歌云盘")
	}
	cli, err := b.accountCLI(setup, accountID)
	if err != nil {
		return nil, fmt.Errorf("加载账号命令行环境失败：%w", err)
	}
	if cli == nil {
		return nil, errors.New("这张卡的账号缺少可用的命令行环境")
	}
	return cli.StartDriveMountContext(ctx, session, "/content/drive")
}

// CancelDriveMounts 在停机排水初段非阻塞取消进行中的云盘挂载授权子进程，避免阻塞 MarkShuttingDown。
func (b *colabRuntimeBridge) CancelDriveMounts() {
	if b == nil {
		return
	}
	d := &b.driveMounts
	d.mu.Lock()
	d.closed = true
	if d.cancel != nil {
		d.cancel()
	}
	for _, attempt := range d.m {
		if attempt.expiry != nil {
			attempt.expiry.Stop()
		}
	}
	clear(d.m)
	d.mu.Unlock()
}

// CloseDriveMounts 在停服关库前停止接收授权并等待本实例启动的 CLI 退出。
func (b *colabRuntimeBridge) CloseDriveMounts() {
	b.CancelDriveMounts()
	b.driveMounts.jobs.Wait()
}

func (b *colabRuntimeBridge) releaseDriveMount(nodeID string, attempt *driveMountAttempt) {
	d := &b.driveMounts
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m[nodeID] == attempt {
		delete(d.m, nodeID)
		attempt.expiry.Stop()
		attempt.mount.Close()
	}
}

// FinishDriveMount 用户授权后通知 CLI 继续。
func (b *colabRuntimeBridge) FinishDriveMount(ctx context.Context, nodeID string) error {
	d := &b.driveMounts
	d.mu.Lock()
	attempt := d.m[nodeID]
	d.mu.Unlock()
	if attempt == nil {
		return errors.New("没有进行中的云盘授权，请重新点「挂载谷歌云盘」")
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-attempt.ready:
	}
	if attempt.err != nil {
		return attempt.err
	}
	if attempt.mount == nil || strings.TrimSpace(attempt.mount.AuthURL) == "" {
		return errors.New("未获取云盘授权链接，请重新发起挂载")
	}
	err := attempt.mount.ContinueContext(ctx, 2*time.Minute)
	if !errors.Is(err, colab.ErrDriveMountPending) && ctx.Err() == nil {
		b.releaseDriveMount(nodeID, attempt)
	}
	return err
}

// PushVoiceLora 把服务器保存的训练音色推送到节点。
func (b *colabRuntimeBridge) PushVoiceLora(ctx context.Context, nodeID, voiceID, localDir string) error {
	entries, err := os.ReadDir(localDir)
	if err != nil {
		return err
	}
	// 配置文件先传、主权重文件（*.safetensors）强制最后传：节点以主权重存在作为「已就绪」判断。
	sort.Slice(entries, func(i, j int) bool {
		ni := strings.ToLower(entries[i].Name())
		nj := strings.ToLower(entries[j].Name())
		wi := strings.HasSuffix(ni, ".safetensors")
		wj := strings.HasSuffix(nj, ".safetensors")
		if wi != wj {
			return !wi
		}
		ii, _ := entries[i].Info()
		jj, _ := entries[j].Info()
		if ii != nil && jj != nil && ii.Size() != jj.Size() {
			return ii.Size() < jj.Size()
		}
		return ni < nj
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
		err = b.UploadToNode(ctx, nodeID, remoteVoiceLoraDirPrefix+"/"+voiceID+"/"+name, f)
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
