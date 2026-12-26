// 本文件实现远端工作台内置一键排障运维模板库及安全远程文件管理（列/读/写/建目录/删，严格防路径穿越）。
package workbench

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os/exec"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

//go:embed save_remote_file.py
var saveRemoteFileScript string

// OpsTemplate 描述一条内置高频排障运维模板。
type OpsTemplate struct {
	ID                 string `json:"id" doc:"模板唯一编号"`
	Title              string `json:"title" doc:"模板中文标题"`
	Category           string `json:"category" doc:"分类（gpu/system/network/model）"`
	Language           string `json:"language" doc:"执行语言（bash 或 python）"`
	Description        string `json:"description" doc:"中文用途说明"`
	RecommendedTimeout int    `json:"recommended_timeout" doc:"推荐超时秒数"`
	Code               string `json:"code" doc:"可直接执行的脚本正文"`
}

// RemoteFileEntry 描述远端节点工作区内的单个文件或目录条目。
type RemoteFileEntry struct {
	Name       string `json:"name" doc:"文件或目录名称"`
	Path       string `json:"path" doc:"相对工作区路径"`
	IsDir      bool   `json:"is_dir" doc:"是否为目录"`
	IsSymlink  bool   `json:"is_symlink,omitempty" doc:"是否为符号链接（不穿透链接判定目录）"`
	Size       int64  `json:"size" doc:"文件大小（字节）"`
	ModifiedAt string `json:"modified_at" doc:"最后修改时间（UTC ISO）"`
}

// RemoteFileListResult 列出远端目录返回结果。
type RemoteFileListResult struct {
	NodeID         string            `json:"node_id" doc:"节点编号"`
	Path           string            `json:"path" doc:"当前相对目录路径"`
	Items          []RemoteFileEntry `json:"items" doc:"目录内条目列表"`
	Total          int               `json:"total" doc:"本次返回的条目数量"`
	TotalEntries   int               `json:"total_entries,omitempty" doc:"目录内有效条目总数（截断前总数）"`
	Truncated      bool              `json:"truncated,omitempty" doc:"目录条目数超过单次浏览上限时是否已截断"`
	SkippedInvalid int               `json:"skipped_invalid,omitempty" doc:"已跳过的非 UTF-8 异常编码文件名数量"`
}

// RemoteFileContentResult 读取远端文本文件内容返回结果。
type RemoteFileContentResult struct {
	NodeID     string `json:"node_id" doc:"节点编号"`
	Path       string `json:"path" doc:"文件相对路径"`
	Content    string `json:"content" doc:"UTF-8 文件正文"`
	Size       int    `json:"size" doc:"字节数"`
	ETag       string `json:"etag,omitempty" doc:"文件内容 SHA-256 校验标识，可用于保存乐观锁"`
	ModifiedAt string `json:"modified_at,omitempty" doc:"文件最后修改时间（UTC ISO）"`
}

// RemoteFileWriteInput 在线写入或新建远端文本文件请求体。
type RemoteFileWriteInput struct {
	Path               string `json:"path" minLength:"1" maxLength:"512" doc:"文件相对路径"`
	Content            string `json:"content" doc:"文件文本内容"`
	ExpectedETag       string `json:"expected_etag,omitempty" maxLength:"128" doc:"填写 new 表示仅新建，或填写期望的当前文件 SHA-256 校验标识，不匹配时返回 409 冲突"`
	ExpectedModifiedAt string `json:"expected_modified_at,omitempty" maxLength:"64" doc:"可选乐观锁：期望的当前文件最后修改时间（UTC ISO），不匹配时返回 409 冲突"`
}

// RemoteFileMkdirInput 在远端工作区新建目录请求体。
type RemoteFileMkdirInput struct {
	Path string `json:"path" minLength:"1" maxLength:"512" doc:"目录相对路径"`
}

// RemoteFileMutationResult 远端文件写/建/删操作回执。
type RemoteFileMutationResult struct {
	OK         bool   `json:"ok" doc:"操作是否成功"`
	Path       string `json:"path" doc:"目标相对路径"`
	Size       int    `json:"size,omitempty" doc:"写入字节数"`
	ETag       string `json:"etag,omitempty" doc:"写入后的文件内容 SHA-256 校验标识"`
	ModifiedAt string `json:"modified_at,omitempty" doc:"写入后的最后修改时间（UTC ISO）"`
	Message    string `json:"message" doc:"中文操作回执"`
}

type simFileEntry struct {
	isDir      bool
	content    string
	modifiedAt string
}

var builtinOpsTemplates = []OpsTemplate{
	{
		ID:                 "cuda-check",
		Title:              "检测显卡与 PyTorch 就绪状态",
		Category:           "gpu",
		Language:           "python",
		Description:        "一键核对当前节点 PyTorch 版本、CUDA 可用性、显卡型号与空闲显存。",
		RecommendedTimeout: 30,
		Code: "import torch\n" +
			"print('PyTorch 版本：', torch.__version__)\n" +
			"print('CUDA 是否可用：', torch.cuda.is_available())\n" +
			"if torch.cuda.is_available():\n" +
			"    free_b, total_b = torch.cuda.mem_get_info(0)\n" +
			"    print('当前显卡：', torch.cuda.get_device_name(0))\n" +
			"    print(f'可用显存：{free_b / (1024**3):.2f} GB / 总显存：{total_b / (1024**3):.2f} GB')\n",
	},
	{
		ID:                 "gpu-memory",
		Title:              "查看显卡显存占用与温度明细",
		Category:           "gpu",
		Language:           "bash",
		Description:        "查看显卡实时算力利用率、显存占用、核心温度与占用进程。",
		RecommendedTimeout: 20,
		Code:               "nvidia-smi\n",
	},
	{
		ID:                 "disk-ram",
		Title:              "排查云端磁盘剩余与内存水位",
		Category:           "system",
		Language:           "bash",
		Description:        "下载大型模型权重前确认单盘剩余空间与主机内存余量，预防爆盘。",
		RecommendedTimeout: 20,
		Code:               "df -h / /content /tmp 2>/dev/null || df -h /\nfree -h\n",
	},
	{
		ID:                 "hf-speed",
		Title:              "测试开源模型社区下载连通性",
		Category:           "network",
		Language:           "bash",
		Description:        "探测开源模型官方站与国内镜像站首包延迟，判断是否需要开启加速镜像。",
		RecommendedTimeout: 30,
		Code: "echo '--- Hugging Face 官方站 ---'\n" +
			"curl -sS -o /dev/null -w 'HTTP %{http_code} | 耗时 %{time_total}s\\n' --max-time 8 https://huggingface.co/ || echo '直连超时'\n" +
			"echo '--- HF-Mirror 加速站 ---'\n" +
			"curl -sS -o /dev/null -w 'HTTP %{http_code} | 耗时 %{time_total}s\\n' --max-time 8 https://hf-mirror.com/ || echo '镜像超时'\n",
	},
	{
		ID:                 "top-processes",
		Title:              "排查高内存与推理引擎进程",
		Category:           "model",
		Language:           "bash",
		Description:        "快速定位正在监听的推理引擎进程及高内存占用任务。",
		RecommendedTimeout: 20,
		Code:               "ps -eo pid,pcpu,pmem,cmd --sort=-pmem | head -n 15\n",
	},
	{
		ID:                 "python-env",
		Title:              "核对核心推理依赖版本一览",
		Category:           "model",
		Language:           "bash",
		Description:        "检查 vllm、transformers、diffusers、accelerate 等关键库是否已就绪。",
		RecommendedTimeout: 30,
		Code:               "python3 -m pip list 2>/dev/null | grep -iE '^(torch|vllm|transformers|diffusers|accelerate|xformers|flash-attn|bitsandbytes)' || echo '未检测到相关推理包'\n",
	},
}

// ListTemplates 返回内置高频排障运维脚本模板列表。
func (s *Service) ListTemplates() []OpsTemplate {
	out := make([]OpsTemplate, len(builtinOpsTemplates))
	copy(out, builtinOpsTemplates)
	return out
}

func sanitizeRemoteRelPath(raw string, allowEmpty bool) (string, error) {
	p := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if p == "" || p == "." || p == "/" {
		if allowEmpty {
			return "", nil
		}
		return "", fmt.Errorf("%w: 文件或目录路径不能为空", ErrInvalidInput)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%w: 禁止使用绝对路径，请提供相对工作区路径", ErrInvalidInput)
	}
	if strings.ContainsRune(p, '\x00') || strings.ContainsAny(p, "\r\n") {
		return "", fmt.Errorf("%w: 路径包含非法控制字符", ErrInvalidInput)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: 禁止使用上级目录路径穿越（..）", ErrInvalidInput)
		}
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		if allowEmpty {
			return "", nil
		}
		return "", fmt.Errorf("%w: 文件或目录路径不能为空", ErrInvalidInput)
	}
	if strings.HasPrefix(cleaned, "..") || strings.HasPrefix(cleaned, "/") {
		return "", fmt.Errorf("%w: 路径越出允许工作区范围", ErrInvalidInput)
	}
	return cleaned, nil
}

func contentSHA256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// remoteDirFDHelperPy 提供 POSIX 环境下基于目录描述符（dir_fd）与 O_DIRECTORY | O_NOFOLLOW 的安全路径锚定与递归删除原语。
const remoteDirFDHelperPy = `import errno, stat
_O_NOFOLLOW = getattr(os, 'O_NOFOLLOW', 0)
_O_NONBLOCK = getattr(os, 'O_NONBLOCK', 0)
_O_DIRECTORY = getattr(os, 'O_DIRECTORY', 0)
_O_CLOEXEC = getattr(os, 'O_CLOEXEC', 0)
_USE_DIR_FD = (os.name == 'posix' and os.open in os.supports_dir_fd and _O_NOFOLLOW != 0 and _O_DIRECTORY != 0)
def _close_fds(fds):
    for fd in fds:
        try:
            os.close(fd)
        except OSError:
            pass
def _push_symlink(root_real, stack, parts, dest):
    if os.path.isabs(dest):
        root_segs = [p for p in root_real.split('/') if p]
        dest_segs = [p for p in dest.split('/') if p and p != '.']
        if len(dest_segs) < len(root_segs) or dest_segs[:len(root_segs)] != root_segs:
            raise SystemExit('PATH_ESCAPE')
        target_parts = dest_segs[len(root_segs):]
        _close_fds(stack[1:])
        del stack[1:]
        parts[:0] = target_parts
    else:
        parts[:0] = [p for p in dest.split('/') if p]
def _resolve_parent(root_real, rel, create_parents=False, follow_final=True):
    parts = [p for p in rel.split('/') if p]
    if not parts:
        raise SystemExit('PATH_ESCAPE')
    root_fd = os.open(root_real, os.O_RDONLY | _O_DIRECTORY | _O_CLOEXEC)
    stack = [root_fd]
    links_left = 40
    try:
        while parts:
            seg = parts.pop(0)
            if seg in ('', '.'):
                continue
            if seg == '..':
                if len(stack) <= 1:
                    raise SystemExit('PATH_ESCAPE')
                os.close(stack.pop())
                continue
            if parts:
                try:
                    nxt = os.open(seg, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=stack[-1])
                    stack.append(nxt)
                    continue
                except FileNotFoundError:
                    if not create_parents:
                        raise
                    try:
                        os.mkdir(seg, 0o750, dir_fd=stack[-1])
                    except FileExistsError:
                        pass
                    try:
                        nxt = os.open(seg, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=stack[-1])
                        stack.append(nxt)
                        continue
                    except OSError as err:
                        if err.errno not in (errno.ELOOP, errno.ENOTDIR):
                            raise
                except OSError as err:
                    if err.errno not in (errno.ELOOP, errno.ENOTDIR):
                        raise
                st = os.lstat(seg, dir_fd=stack[-1])
                if not stat.S_ISLNK(st.st_mode):
                    raise SystemExit('NOT_DIR')
                links_left -= 1
                if links_left < 0:
                    raise SystemExit('PATH_ESCAPE')
                _push_symlink(root_real, stack, parts, os.readlink(seg, dir_fd=stack[-1]))
                continue
            if follow_final:
                try:
                    st = os.lstat(seg, dir_fd=stack[-1])
                except FileNotFoundError:
                    parent_fd = stack.pop()
                    _close_fds(stack)
                    return parent_fd, seg
                if stat.S_ISLNK(st.st_mode):
                    links_left -= 1
                    if links_left < 0:
                        raise SystemExit('PATH_ESCAPE')
                    _push_symlink(root_real, stack, parts, os.readlink(seg, dir_fd=stack[-1]))
                    if not parts:
                        raise SystemExit('PATH_ESCAPE')
                    continue
            parent_fd = stack.pop()
            _close_fds(stack)
            return parent_fd, seg
        raise SystemExit('PATH_ESCAPE')
    except BaseException:
        _close_fds(stack)
        raise
def _open_dir_in_root(root_real, rel, create=False):
    parts = [p for p in rel.split('/') if p]
    root_fd = os.open(root_real, os.O_RDONLY | _O_DIRECTORY | _O_CLOEXEC)
    stack = [root_fd]
    links_left = 40
    try:
        while parts:
            seg = parts.pop(0)
            if seg in ('', '.'):
                continue
            if seg == '..':
                if len(stack) <= 1:
                    raise SystemExit('PATH_ESCAPE')
                os.close(stack.pop())
                continue
            try:
                nxt = os.open(seg, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=stack[-1])
                stack.append(nxt)
                continue
            except FileNotFoundError:
                if not create:
                    raise SystemExit('FILE_NOT_FOUND')
                try:
                    os.mkdir(seg, 0o750, dir_fd=stack[-1])
                except FileExistsError:
                    pass
                try:
                    nxt = os.open(seg, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=stack[-1])
                    stack.append(nxt)
                    continue
                except OSError as err:
                    if err.errno not in (errno.ELOOP, errno.ENOTDIR):
                        raise
            except OSError as err:
                if err.errno not in (errno.ELOOP, errno.ENOTDIR):
                    raise
            st = os.lstat(seg, dir_fd=stack[-1])
            if not stat.S_ISLNK(st.st_mode):
                raise SystemExit('NOT_DIR')
            links_left -= 1
            if links_left < 0:
                raise SystemExit('PATH_ESCAPE')
            _push_symlink(root_real, stack, parts, os.readlink(seg, dir_fd=stack[-1]))
        dir_fd = stack.pop()
        _close_fds(stack)
        return dir_fd
    except BaseException:
        _close_fds(stack)
        raise
`

func simNodeUsedBytes(fs map[string]*simFileEntry) int64 {
	var total int64
	for _, entry := range fs {
		if entry != nil && !entry.isDir {
			total += int64(len(entry.content))
		}
	}
	return total
}

func (s *Service) simTotalUsedBytesLocked() int64 {
	var total int64
	for _, fs := range s.simFiles {
		total += simNodeUsedBytes(fs)
	}
	return total
}

func (s *Service) simByteLimits() (int64, int64) {
	perNode := s.simMaxNodeBytes
	if perNode <= 0 {
		perNode = MaxSimBytesPerNode
	}
	total := s.simMaxTotalBytes
	if total <= 0 {
		total = MaxSimTotalBytes
	}
	return perNode, total
}

func (s *Service) evictOldestSimNodeLocked(excludeNodeID string) bool {
	var oldestID string
	var oldestSeq uint64
	for id := range s.simFiles {
		if id == excludeNodeID {
			continue
		}
		seq := s.simFilesOrder[id]
		if oldestID == "" || seq < oldestSeq {
			oldestID = id
			oldestSeq = seq
		}
	}
	if oldestID == "" {
		return false
	}
	delete(s.simFiles, oldestID)
	delete(s.simFilesOrder, oldestID)
	return true
}

func (s *Service) ensureSimNodeFS(nodeID string) map[string]*simFileEntry {
	s.simFilesMu.Lock()
	defer s.simFilesMu.Unlock()
	return s.ensureSimNodeFSLocked(nodeID)
}

func (s *Service) ensureSimNodeFSLocked(nodeID string) map[string]*simFileEntry {
	if s.simFiles == nil {
		s.simFiles = make(map[string]map[string]*simFileEntry)
	}
	if s.simFilesOrder == nil {
		s.simFilesOrder = make(map[string]uint64)
	}
	fs, ok := s.simFiles[nodeID]
	if !ok {
		// 若驻留模拟节点数已达上限，按单调访问序号淘汰最久未访问的旧节点沙箱，防长期演练内存慢漏。
		for len(s.simFiles) >= MaxSimFileNodes {
			if !s.evictOldestSimNodeLocked(nodeID) {
				break
			}
		}
		now := core.UTCNowISO()
		fs = map[string]*simFileEntry{
			"README.md": {
				isDir:      false,
				content:    "# 星穹算力台演练工作区\n\n此目录为离线演练隔离沙箱，可用于测试在线文件浏览、编辑、建目录与删除。\n",
				modifiedAt: now,
			},
			"models": {
				isDir:      true,
				modifiedAt: now,
			},
			"scripts": {
				isDir:      true,
				modifiedAt: now,
			},
			"scripts/check_gpu.py": {
				isDir:      false,
				content:    "import torch\nprint('CUDA available:', torch.cuda.is_available())\n",
				modifiedAt: now,
			},
		}
		s.simFiles[nodeID] = fs
	}
	s.simFilesSeq++
	s.simFilesOrder[nodeID] = s.simFilesSeq
	return fs
}

func (s *Service) checkNodeForFileOp(ctx context.Context, nodeID string) (NodeTarget, core.RuntimeMode, error) {
	node, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return NodeTarget{}, "", err
	}
	if node.Status == "stopped" {
		return NodeTarget{}, "", ErrNodeStopped
	}
	mode := s.RuntimeMode(ctx)
	if mode == core.ModeLive && node.Mode == string(core.ModeSimulation) {
		return NodeTarget{}, "", ErrSimulationNode
	}
	return node, mode, nil
}

func remoteWorkspaceRoot(node NodeTarget) string {
	if strings.EqualFold(node.SourceType, "ssh") {
		return "."
	}
	return "/content"
}

// isLocalProcessExitError 识别本地测试执行器（exec.Command 或测试桩）返回的进程非零退出码错误，
// 避免与真实远端隧道/鉴权/失联类基础设施执行错误混淆。
func isLocalProcessExitError(err error) bool {
	if err == nil {
		return false
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return true
	}
	msg := strings.TrimSpace(err.Error())
	var rest string
	switch {
	case strings.HasPrefix(msg, "exit status "):
		rest = strings.TrimPrefix(msg, "exit status ")
	case strings.HasPrefix(msg, "exit "):
		rest = strings.TrimPrefix(msg, "exit ")
	default:
		return false
	}
	if rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return false
		}
	}
	return true
}

// classifyRemoteFileError 将远端文件操作脚本错误与基础设施故障严格分类，并剥离未预期脚本堆栈。
func classifyRemoteFileError(opLabel string, out ExecOutput, execErr error) error {
	rawStderr := strings.TrimSpace(out.Stderr)
	// 对齐真实执行器契约：通道、鉴权、缺令牌或云端运行时失联时 execErr != nil（非本地进程退出码），
	// 须优先于 rawStderr 业务关键字扫描统一返回 503，避免纯中文错误落入 500 或上游 NOT_FOUND 误报 404。
	if execErr != nil && !isLocalProcessExitError(execErr) {
		log.Printf("[工作台] %s底层执行通道异常：%s", opLabel, redactWorkbenchLogError(execErr.Error()))
		return fmt.Errorf("%w: %s超时或远端连接中断，请稍后重试", ErrRemoteUnavailable, opLabel)
	}
	if rawStderr != "" {
		switch {
		case strings.Contains(rawStderr, "VERSION_CONFLICT"):
			return ErrFileConflict
		case strings.Contains(rawStderr, "IN_PLACE_FILE_TOO_LARGE"):
			return fmt.Errorf("%w: 目标文件超过 10 MB 在线原地覆盖上限，请改用终端命令行处理大文件", ErrFileTooLarge)
		case strings.Contains(rawStderr, "FILE_TOO_LARGE"):
			return fmt.Errorf("%w: 远端文件体积超出 10 MB 在线处理上限", ErrFileTooLarge)
		case strings.Contains(rawStderr, "DISK_SPACE_LOW"):
			return fmt.Errorf("%w: 远端目标分区剩余磁盘空间不足，无法安全写入该文件，请清理节点空间后重试", ErrRemoteFileIO)
		case strings.Contains(rawStderr, "PATH_ESCAPE"):
			return fmt.Errorf("%w: %s失败：路径越出允许工作区范围", ErrInvalidInput, opLabel)
		case strings.Contains(rawStderr, "FILE_NOT_FOUND") || strings.Contains(rawStderr, "NOT_FOUND"):
			return fmt.Errorf("%w: %s失败：目标文件或目录不存在", ErrFileNotFound, opLabel)
		case strings.Contains(rawStderr, "NOT_DIR") || strings.Contains(rawStderr, "父路径不是目录"):
			return fmt.Errorf("%w: %s失败：目标或父路径不是目录", ErrInvalidInput, opLabel)
		case strings.Contains(rawStderr, "NOT_REGULAR_FILE") || strings.Contains(rawStderr, "目标不是普通文件"):
			return fmt.Errorf("%w: %s失败：目标不是可在线操作的普通文件", ErrInvalidInput, opLabel)
		}
		// 保留原地覆写失败时的恢复副本文件名提示，但彻底剥离前置脚本调用堆栈（从末次出现提取，避开堆栈源码行）。
		if idx := strings.LastIndex(rawStderr, "还原也失败，原内容已保存在 "); idx >= 0 {
			notice := rawStderr[idx:]
			if nl := strings.IndexAny(notice, "\r\n"); nl >= 0 {
				notice = notice[:nl]
			}
			notice = strings.TrimSpace(notice)
			if len(notice) > 240 {
				notice = notice[:240]
			}
			return fmt.Errorf("%w: %s失败：%s", ErrRemoteFileIO, opLabel, notice)
		}
		if summary := extractSafeRemoteIOHint(rawStderr); summary != "" {
			return fmt.Errorf("%w: %s失败：%s", ErrRemoteFileIO, opLabel, summary)
		}
	}

	if execErr != nil {
		if isRemoteInfraTransportError(execErr, rawStderr) {
			return fmt.Errorf("%w: %s超时或远端连接中断，请稍后重试", ErrRemoteUnavailable, opLabel)
		}
		if rawStderr == "" {
			return fmt.Errorf("%w: %s超时或远端通道异常，请稍后重试", ErrRemoteUnavailable, opLabel)
		}
	}
	return fmt.Errorf("%w: %s发生未预期远端异常，请稍后通过终端排查", ErrRemoteFileIO, opLabel)
}

func extractSafeRemoteIOHint(stderr string) string {
	lines := strings.Split(stderr, "\n")
	var lastLine string
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line != "" {
			lastLine = line
			break
		}
	}
	if lastLine == "" {
		return ""
	}
	lower := strings.ToLower(lastLine)
	// 仅放行明确的磁盘/权限类系统错误末行摘要，严禁透出堆栈帧或未知脚本异常明细。
	isSafeIO := strings.HasPrefix(lastLine, "OSError:") ||
		strings.HasPrefix(lastLine, "PermissionError:") ||
		strings.HasPrefix(lastLine, "IsADirectoryError:") ||
		strings.Contains(lower, "no space left on device") ||
		strings.Contains(lower, "disk full") ||
		strings.Contains(lower, "read-only file system") ||
		strings.Contains(lower, "permission denied") ||
		strings.Contains(lastLine, "文件未完整写入")
	if !isSafeIO {
		return ""
	}
	if strings.Contains(lastLine, `File "`) || strings.Contains(lower, "traceback") {
		return ""
	}
	if len(lastLine) > 200 {
		end := 200
		for end > 0 && !utf8.RuneStart(lastLine[end]) {
			end--
		}
		lastLine = lastLine[:end]
	}
	return lastLine
}

func isRemoteInfraTransportError(execErr error, rawStderr string) bool {
	if execErr == nil {
		return false
	}
	if errors.Is(execErr, context.DeadlineExceeded) || errors.Is(execErr, context.Canceled) {
		return true
	}
	msg := strings.ToLower(execErr.Error() + " " + rawStderr)
	for _, marker := range []string{
		"timeout", "timed out", "deadline exceeded",
		"eof", "broken pipe", "connection reset", "connection refused",
		"ssh", "tunnel", "dial ", "handshake", "network is unreachable",
		"no route to host", "closed network connection", "unavailable",
		"隧道", "代理令牌", "实时隧道", "活跃运行时", "官方 cli 会话",
		"刷新运行时", "连接中断", "鉴权失败", "连接配置", "超时",
	} {
		if strings.Contains(msg, marker) {
			return true
		}
	}
	return false
}

// ListFiles 列出指定节点工作区内的文件与子目录（支持演练沙箱与真实节点）。
func (s *Service) ListFiles(ctx context.Context, nodeID, relPath string) (RemoteFileListResult, error) {
	node, mode, err := s.checkNodeForFileOp(ctx, nodeID)
	if err != nil {
		return RemoteFileListResult{}, err
	}
	rel, err := sanitizeRemoteRelPath(relPath, true)
	if err != nil {
		return RemoteFileListResult{}, err
	}
	if mode == core.ModeSimulation {
		s.simFilesMu.Lock()
		defer s.simFilesMu.Unlock()
		fs := s.ensureSimNodeFSLocked(node.ID)
		if rel != "" {
			ent, ok := fs[rel]
			if !ok {
				return RemoteFileListResult{}, fmt.Errorf("%w: 目录不存在「%s」", ErrFileNotFound, rel)
			}
			if !ent.isDir {
				return RemoteFileListResult{}, fmt.Errorf("%w: 目标路径不是目录「%s」", ErrInvalidInput, rel)
			}
		}
		items := make([]RemoteFileEntry, 0)
		for k, v := range fs {
			parent := path.Dir(k)
			if parent == "." {
				parent = ""
			}
			if parent != rel {
				continue
			}
			items = append(items, RemoteFileEntry{
				Name:       path.Base(k),
				Path:       k,
				IsDir:      v.isDir,
				Size:       int64(len(v.content)),
				ModifiedAt: v.modifiedAt,
			})
		}
		sort.Slice(items, func(i, j int) bool {
			if items[i].IsDir != items[j].IsDir {
				return items[i].IsDir
			}
			return items[i].Name < items[j].Name
		})
		return RemoteFileListResult{
			NodeID:       node.ID,
			Path:         rel,
			Items:        items,
			Total:        len(items),
			TotalEntries: len(items),
		}, nil
	}

	if s.executor == nil {
		return RemoteFileListResult{}, ErrExecutorUnavailable
	}
	if !s.acquireNodeExecSlot(node.ID) {
		return RemoteFileListResult{}, ErrNodeExecBusy
	}
	defer s.releaseNodeExecSlot(node.ID)
	payloadB64 := base64.StdEncoding.EncodeToString([]byte(rel))
	rootB64 := base64.StdEncoding.EncodeToString([]byte(remoteWorkspaceRoot(node)))
	py := "import os, json, base64, datetime, heapq\n" + remoteDirFDHelperPy + fmt.Sprintf(`
root = os.path.realpath(base64.b64decode(%q).decode('utf-8'))
rel = base64.b64decode(%q).decode('utf-8')
max_entries = %d
def _valid_utf8_name(name):
    try:
        name.encode('utf-8', 'strict')
        return True
    except UnicodeEncodeError:
        return False
class _RevEntry:
    __slots__ = ('is_dir', 's')
    def __init__(self, is_dir, s):
        self.is_dir = bool(is_dir)
        self.s = s
    def _rank(self):
        return (0 if self.is_dir else 1, self.s)
    def __lt__(self, other):
        return self._rank() > other._rank()
    def __eq__(self, other):
        return self._rank() == other._rank()
def _iter_entries(handle):
    if isinstance(handle, int) and hasattr(os, 'scandir') and os.scandir in getattr(os, 'supports_fd', set()):
        with os.scandir(handle) as it:
            for ent in it:
                try:
                    is_dir = ent.is_dir(follow_symlinks=False)
                except OSError:
                    is_dir = False
                yield ent.name, is_dir
    elif not isinstance(handle, int) and hasattr(os, 'scandir') and type(getattr(os, 'listdir', None)).__name__ == 'builtin_function_or_method':
        with os.scandir(handle) as it:
            for ent in it:
                try:
                    is_dir = ent.is_dir(follow_symlinks=False)
                except OSError:
                    is_dir = False
                yield ent.name, is_dir
    else:
        for name in os.listdir(handle):
            yield name, False
def _pick_bounded_names(handle):
    heap = []
    skipped = 0
    total = 0
    for name, is_dir in _iter_entries(handle):
        if not _valid_utf8_name(name):
            skipped += 1
            continue
        total += 1
        item = _RevEntry(is_dir, name)
        if len(heap) < max_entries:
            heapq.heappush(heap, item)
        elif item._rank() < heap[0]._rank():
            heapq.heapreplace(heap, item)
    heap.sort(key=lambda x: x._rank())
    return [x.s for x in heap], total, skipped, total > max_entries
items = []
skipped_invalid = 0
truncated = False
total_entries = 0
if _USE_DIR_FD:
    dir_fd = _open_dir_in_root(root, rel, create=False)
    try:
        valid_names, total_entries, skipped_invalid, truncated = _pick_bounded_names(dir_fd)
        for name in valid_names:
            try:
                st = os.lstat(name, dir_fd=dir_fd)
                is_symlink = stat.S_ISLNK(st.st_mode)
                is_dir = stat.S_ISDIR(st.st_mode)
                rel_item = (rel + '/' + name) if rel else name
                mtime = datetime.datetime.fromtimestamp(st.st_mtime, datetime.timezone.utc).strftime('%%Y-%%m-%%dT%%H:%%M:%%SZ')
                items.append({'name': name, 'path': rel_item, 'is_dir': is_dir, 'is_symlink': is_symlink, 'size': 0 if is_dir else int(st.st_size), 'modified_at': mtime})
            except Exception:
                continue
    finally:
        os.close(dir_fd)
else:
    target = os.path.realpath(os.path.join(root, rel)) if rel else root
    if target != root and not target.startswith(root.rstrip(os.sep) + os.sep):
        raise SystemExit('PATH_ESCAPE')
    if not os.path.isdir(target):
        if os.path.lexists(target):
            raise SystemExit('NOT_DIR')
        cur = os.path.dirname(target)
        while cur and cur != root and cur.startswith(root.rstrip(os.sep) + os.sep):
            if os.path.lexists(cur) and not os.path.isdir(cur):
                raise SystemExit('NOT_DIR')
            nxt = os.path.dirname(cur)
            if nxt == cur:
                break
            cur = nxt
        raise SystemExit('FILE_NOT_FOUND')
    valid_names, total_entries, skipped_invalid, truncated = _pick_bounded_names(target)
    for name in valid_names:
        full = os.path.join(target, name)
        try:
            st = os.lstat(full)
            is_symlink = stat.S_ISLNK(st.st_mode)
            is_dir = stat.S_ISDIR(st.st_mode)
            rel_item = (rel + '/' + name) if rel else name
            mtime = datetime.datetime.fromtimestamp(st.st_mtime, datetime.timezone.utc).strftime('%%Y-%%m-%%dT%%H:%%M:%%SZ')
            items.append({'name': name, 'path': rel_item, 'is_dir': is_dir, 'is_symlink': is_symlink, 'size': 0 if is_dir else int(st.st_size), 'modified_at': mtime})
        except Exception:
            continue
items.sort(key=lambda x: (not x['is_dir'], x['name']))
print(json.dumps({'items': items, 'truncated': truncated, 'total_entries': total_entries, 'skipped_invalid': skipped_invalid}, ensure_ascii=True))
`, rootB64, payloadB64, MaxRemoteListEntries)
	out, execErr := s.executor.Exec(ctx, node, "python", py, 30*time.Second)
	if execErr != nil || out.ExitCode != 0 {
		return RemoteFileListResult{}, classifyRemoteFileError("读取远端目录", out, execErr)
	}
	trimmedOut := strings.TrimSpace(out.Stdout)
	var items []RemoteFileEntry
	var truncated bool
	var totalEntries int
	var skippedInvalid int
	if strings.HasPrefix(trimmedOut, "[") {
		if err := json.Unmarshal([]byte(trimmedOut), &items); err != nil {
			return RemoteFileListResult{}, fmt.Errorf("解析远端目录列表失败: %w", err)
		}
		totalEntries = len(items)
	} else {
		var envelope struct {
			Items          []RemoteFileEntry `json:"items"`
			Truncated      bool              `json:"truncated"`
			TotalEntries   int               `json:"total_entries"`
			SkippedInvalid int               `json:"skipped_invalid"`
		}
		if err := json.Unmarshal([]byte(trimmedOut), &envelope); err != nil {
			return RemoteFileListResult{}, fmt.Errorf("解析远端目录列表失败: %w", err)
		}
		items = envelope.Items
		truncated = envelope.Truncated
		totalEntries = envelope.TotalEntries
		skippedInvalid = envelope.SkippedInvalid
	}
	if items == nil {
		items = []RemoteFileEntry{}
	}
	if totalEntries < len(items) {
		totalEntries = len(items)
	}
	return RemoteFileListResult{
		NodeID:         node.ID,
		Path:           rel,
		Items:          items,
		Total:          len(items),
		TotalEntries:   totalEntries,
		Truncated:      truncated,
		SkippedInvalid: skippedInvalid,
	}, nil
}

// ReadFileContent 读取远端工作区指定文本文件内容（限制 10 MB 防内存溢出）。
func (s *Service) ReadFileContent(ctx context.Context, nodeID, relPath string) (RemoteFileContentResult, error) {
	node, mode, err := s.checkNodeForFileOp(ctx, nodeID)
	if err != nil {
		return RemoteFileContentResult{}, err
	}
	rel, err := sanitizeRemoteRelPath(relPath, false)
	if err != nil {
		return RemoteFileContentResult{}, err
	}
	if mode == core.ModeSimulation {
		s.simFilesMu.Lock()
		defer s.simFilesMu.Unlock()
		fs := s.ensureSimNodeFSLocked(node.ID)
		ent, ok := fs[rel]
		if !ok {
			return RemoteFileContentResult{}, fmt.Errorf("%w: 文件不存在「%s」", ErrFileNotFound, rel)
		}
		if ent.isDir {
			return RemoteFileContentResult{}, fmt.Errorf("%w: 目标路径是目录「%s」", ErrInvalidInput, rel)
		}
		return RemoteFileContentResult{
			NodeID:     node.ID,
			Path:       rel,
			Content:    ent.content,
			Size:       len(ent.content),
			ETag:       contentSHA256Hex([]byte(ent.content)),
			ModifiedAt: ent.modifiedAt,
		}, nil
	}
	if s.executor == nil {
		return RemoteFileContentResult{}, ErrExecutorUnavailable
	}
	if !s.acquireNodeExecSlot(node.ID) {
		return RemoteFileContentResult{}, ErrNodeExecBusy
	}
	defer s.releaseNodeExecSlot(node.ID)
	payloadB64 := base64.StdEncoding.EncodeToString([]byte(rel))
	rootB64 := base64.StdEncoding.EncodeToString([]byte(remoteWorkspaceRoot(node)))
	py := "import os, base64, json, hashlib, datetime\n" + remoteDirFDHelperPy + fmt.Sprintf(`
root = os.path.realpath(base64.b64decode(%q).decode('utf-8'))
rel = base64.b64decode(%q).decode('utf-8')
limit = %d
def _read_bounded(stream):
    chunks = []
    total = 0
    while True:
        chunk = stream.read(min(262144, limit + 1 - total))
        if not chunk:
            break
        total += len(chunk)
        if total > limit:
            raise SystemExit('FILE_TOO_LARGE')
        chunks.append(chunk)
    return b''.join(chunks)
if _USE_DIR_FD:
    import fcntl
    try:
        parent_fd, leaf = _resolve_parent(root, rel, create_parents=False, follow_final=True)
    except FileNotFoundError:
        raise SystemExit('FILE_NOT_FOUND')
    try:
        try:
            fd = os.open(leaf, os.O_RDONLY | _O_NOFOLLOW | _O_NONBLOCK | _O_CLOEXEC, dir_fd=parent_fd)
        except FileNotFoundError:
            raise SystemExit('FILE_NOT_FOUND')
        except OSError as err:
            if err.errno in (errno.ELOOP, errno.ENXIO, errno.EISDIR):
                raise SystemExit('NOT_REGULAR_FILE')
            raise
        with os.fdopen(fd, 'rb') as f:
            st = os.fstat(f.fileno())
            if not stat.S_ISREG(st.st_mode):
                raise SystemExit('NOT_REGULAR_FILE')
            fcntl.flock(f.fileno(), fcntl.LOCK_SH)
            st = os.fstat(f.fileno())
            if st.st_size > limit:
                raise SystemExit('FILE_TOO_LARGE')
            raw = _read_bounded(f)
            mtime = datetime.datetime.fromtimestamp(st.st_mtime, datetime.timezone.utc).strftime('%%Y-%%m-%%dT%%H:%%M:%%SZ')
    finally:
        os.close(parent_fd)
else:
    target = os.path.realpath(os.path.join(root, rel))
    if target == root or not target.startswith(root.rstrip(os.sep) + os.sep):
        raise SystemExit('PATH_ESCAPE')
    if not os.path.isfile(target):
        raise SystemExit('FILE_NOT_FOUND')
    with open(target, 'rb') as f:
        st = os.fstat(f.fileno())
        if not stat.S_ISREG(st.st_mode):
            raise SystemExit('NOT_REGULAR_FILE')
        if st.st_size > limit:
            raise SystemExit('FILE_TOO_LARGE')
        raw = _read_bounded(f)
        mtime = datetime.datetime.fromtimestamp(st.st_mtime, datetime.timezone.utc).strftime('%%Y-%%m-%%dT%%H:%%M:%%SZ')
print(json.dumps({'b64': base64.b64encode(raw).decode('ascii'), 'etag': hashlib.sha256(raw).hexdigest(), 'modified_at': mtime}))
`, rootB64, payloadB64, MaxRemoteFileSizeBytes)
	out, execErr := s.executor.Exec(ctx, node, "python", py, 30*time.Second)
	if execErr != nil || out.ExitCode != 0 {
		return RemoteFileContentResult{}, classifyRemoteFileError("读取远端文件", out, execErr)
	}
	trimmedOut := strings.TrimSpace(out.Stdout)
	var envelope struct {
		B64        *string `json:"b64"`
		ETag       string  `json:"etag"`
		ModifiedAt string  `json:"modified_at"`
	}
	if err := json.Unmarshal([]byte(trimmedOut), &envelope); err != nil || envelope.B64 == nil || envelope.ETag == "" {
		return RemoteFileContentResult{}, fmt.Errorf("远端文件内容回执不完整，请重新读取")
	}
	b64Payload, etag, modifiedAt := *envelope.B64, envelope.ETag, envelope.ModifiedAt
	decoded, decErr := base64.StdEncoding.DecodeString(b64Payload)
	if decErr != nil {
		return RemoteFileContentResult{}, fmt.Errorf("解码远端文件内容失败: %w", decErr)
	}
	if len(decoded) > MaxRemoteFileSizeBytes {
		return RemoteFileContentResult{}, fmt.Errorf("%w: 远端文件体积超出 10 MB 在线读取上限", ErrFileTooLarge)
	}
	if !utf8.Valid(decoded) {
		return RemoteFileContentResult{}, fmt.Errorf("%w: 工作台仅支持 UTF-8 文本，请先将文件副本转换为 UTF-8 编码", ErrInvalidInput)
	}
	if want := contentSHA256Hex(decoded); !strings.EqualFold(etag, want) {
		return RemoteFileContentResult{}, fmt.Errorf("远端文件内容与校验标识不符，请重新读取")
	} else {
		etag = want
	}
	return RemoteFileContentResult{
		NodeID:     node.ID,
		Path:       rel,
		Content:    string(decoded),
		Size:       len(decoded),
		ETag:       etag,
		ModifiedAt: modifiedAt,
	}, nil
}

// WriteFileContent 在线保存或新建远端工作区文本文件。
func (s *Service) WriteFileContent(ctx context.Context, nodeID string, in RemoteFileWriteInput) (RemoteFileMutationResult, error) {
	node, mode, err := s.checkNodeForFileOp(ctx, nodeID)
	if err != nil {
		return RemoteFileMutationResult{}, err
	}
	rel, err := sanitizeRemoteRelPath(in.Path, false)
	if err != nil {
		return RemoteFileMutationResult{}, err
	}
	if len(in.Content) > MaxRemoteFileSizeBytes {
		return RemoteFileMutationResult{}, fmt.Errorf("%w: 写入内容超出 10 MB 单次上限", ErrFileTooLarge)
	}
	expectedETag := strings.TrimSpace(in.ExpectedETag)
	expectedMTime := strings.TrimSpace(in.ExpectedModifiedAt)
	if mode == core.ModeSimulation {
		s.simFilesMu.Lock()
		defer s.simFilesMu.Unlock()
		fs := s.ensureSimNodeFSLocked(node.ID)
		if _, exists := fs[rel]; !exists && len(fs) >= MaxSimFilesPerNode {
			return RemoteFileMutationResult{}, fmt.Errorf("%w: 演练节点工作区条目数已达 %d 条上限，请先清理旧文件", ErrInvalidInput, MaxSimFilesPerNode)
		}
		now := core.UTCNowISO()
		item := fs[rel]
		if item != nil && item.isDir {
			return RemoteFileMutationResult{}, fmt.Errorf("%w: 目标是现有目录", ErrInvalidInput)
		}
		if expectedETag == "new" {
			if item != nil || expectedMTime != "" {
				return RemoteFileMutationResult{}, ErrFileConflict
			}
		} else if expectedETag != "" || expectedMTime != "" {
			if item == nil {
				return RemoteFileMutationResult{}, ErrFileConflict
			}
			if expectedMTime != "" && item.modifiedAt != expectedMTime {
				return RemoteFileMutationResult{}, ErrFileConflict
			}
			if expectedETag != "" && !strings.EqualFold(contentSHA256Hex([]byte(item.content)), expectedETag) {
				return RemoteFileMutationResult{}, ErrFileConflict
			}
		}
		need := 0
		if item == nil {
			need++
		}
		for dir := path.Dir(rel); dir != "." && dir != "" && dir != "/"; dir = path.Dir(dir) {
			if d := fs[dir]; d == nil {
				need++
			} else if !d.isDir {
				return RemoteFileMutationResult{}, fmt.Errorf("%w: 父路径已是文件", ErrInvalidInput)
			}
		}
		if len(fs)+need > MaxSimFilesPerNode {
			return RemoteFileMutationResult{}, fmt.Errorf("%w: 演练工作区条目超过上限", ErrInvalidInput)
		}
		// 校验演练沙箱单节点与全局内存总字节上限，超出全局上限时按最近最少使用淘汰其他旧节点。
		maxNodeBytes, maxTotalBytes := s.simByteLimits()
		var oldSize int64
		if item != nil {
			oldSize = int64(len(item.content))
		}
		delta := int64(len(in.Content)) - oldSize
		nodeBytes := simNodeUsedBytes(fs)
		if delta > 0 {
			if nodeBytes+delta > maxNodeBytes {
				return RemoteFileMutationResult{}, fmt.Errorf("%w: 演练节点工作区总占用已达单节点内存上限，请先清理旧文件", ErrInvalidInput)
			}
			for s.simTotalUsedBytesLocked()+delta > maxTotalBytes {
				if !s.evictOldestSimNodeLocked(node.ID) {
					break
				}
			}
			if s.simTotalUsedBytesLocked()+delta > maxTotalBytes {
				return RemoteFileMutationResult{}, fmt.Errorf("%w: 演练模式全局内存沙箱总占用已达上限，请先清理旧文件", ErrInvalidInput)
			}
		}
		// 校验完整条路径后再创建目录，避免失败时留下半成品。
		for dir := path.Dir(rel); dir != "." && dir != "" && dir != "/"; dir = path.Dir(dir) {
			if _, exists := fs[dir]; !exists {
				if len(fs) >= MaxSimFilesPerNode {
					return RemoteFileMutationResult{}, fmt.Errorf("%w: 演练节点工作区条目数已达 %d 条上限，请先清理旧文件", ErrInvalidInput, MaxSimFilesPerNode)
				}
				fs[dir] = &simFileEntry{isDir: true, modifiedAt: now}
			}
		}
		fs[rel] = &simFileEntry{isDir: false, content: in.Content, modifiedAt: now}
		return RemoteFileMutationResult{
			OK:         true,
			Path:       rel,
			Size:       len(in.Content),
			ETag:       contentSHA256Hex([]byte(in.Content)),
			ModifiedAt: now,
			Message:    fmt.Sprintf("已保存文件「%s」（%d 字节）", rel, len(in.Content)),
		}, nil
	}
	if s.executor == nil {
		return RemoteFileMutationResult{}, ErrExecutorUnavailable
	}
	payloadB64 := base64.StdEncoding.EncodeToString([]byte(rel))
	rootB64 := base64.StdEncoding.EncodeToString([]byte(remoteWorkspaceRoot(node)))
	py := saveRemoteFileScript + fmt.Sprintf("\nsave_file(%q, %q, %d, base64.b64decode(%q).decode(), base64.b64decode(%q).decode())\n", rootB64, payloadB64, len(in.Content), base64.StdEncoding.EncodeToString([]byte(expectedETag)), base64.StdEncoding.EncodeToString([]byte(expectedMTime)))
	stream, ok := s.executor.(interface {
		ExecPythonInput(context.Context, NodeTarget, string, io.Reader, time.Duration) (ExecOutput, error)
	})
	if !ok {
		return RemoteFileMutationResult{}, ErrExecutorUnavailable
	}
	if !s.acquireNodeExecSlot(node.ID) {
		return RemoteFileMutationResult{}, ErrNodeExecBusy
	}
	defer s.releaseNodeExecSlot(node.ID)
	out, execErr := stream.ExecPythonInput(ctx, node, py, strings.NewReader(in.Content), 120*time.Second)
	if execErr != nil || out.ExitCode != 0 {
		return RemoteFileMutationResult{}, classifyRemoteFileError("写入远端文件", out, execErr)
	}
	etag := contentSHA256Hex([]byte(in.Content))
	var receipt struct {
		Size       *int   `json:"size"`
		ETag       string `json:"etag"`
		ModifiedAt string `json:"modified_at"`
	}
	if err := json.Unmarshal([]byte(out.Stdout), &receipt); err != nil || receipt.Size == nil || *receipt.Size != len(in.Content) || !strings.EqualFold(receipt.ETag, etag) {
		return RemoteFileMutationResult{}, fmt.Errorf("远端保存回执校验失败，请重新读取文件确认保存结果")
	}
	modifiedAt := receipt.ModifiedAt
	return RemoteFileMutationResult{
		OK:         true,
		Path:       rel,
		Size:       len(in.Content),
		ETag:       etag,
		ModifiedAt: modifiedAt,
		Message:    fmt.Sprintf("已保存远端文件「%s」（%d 字节）", rel, len(in.Content)),
	}, nil
}

// MakeDir 在远端节点工作区创建新目录。
func (s *Service) MakeDir(ctx context.Context, nodeID, relPath string) (RemoteFileMutationResult, error) {
	node, mode, err := s.checkNodeForFileOp(ctx, nodeID)
	if err != nil {
		return RemoteFileMutationResult{}, err
	}
	rel, err := sanitizeRemoteRelPath(relPath, false)
	if err != nil {
		return RemoteFileMutationResult{}, err
	}
	if mode == core.ModeSimulation {
		s.simFilesMu.Lock()
		defer s.simFilesMu.Unlock()
		fs := s.ensureSimNodeFSLocked(node.ID)
		now := core.UTCNowISO()
		need := 0
		for dir := rel; dir != "." && dir != "" && dir != "/"; dir = path.Dir(dir) {
			if existing, ok := fs[dir]; ok {
				if !existing.isDir {
					return RemoteFileMutationResult{}, fmt.Errorf("%w: 同名文件已存在「%s」", ErrInvalidInput, dir)
				}
			} else {
				need++
			}
		}
		if len(fs)+need > MaxSimFilesPerNode {
			return RemoteFileMutationResult{}, fmt.Errorf("%w: 演练节点工作区条目数已达 %d 条上限，请先清理旧文件", ErrInvalidInput, MaxSimFilesPerNode)
		}
		for dir := rel; dir != "." && dir != "" && dir != "/"; dir = path.Dir(dir) {
			if _, exists := fs[dir]; !exists {
				fs[dir] = &simFileEntry{isDir: true, modifiedAt: now}
			}
		}
		return RemoteFileMutationResult{OK: true, Path: rel, Message: fmt.Sprintf("已创建目录「%s」", rel)}, nil
	}
	if s.executor == nil {
		return RemoteFileMutationResult{}, ErrExecutorUnavailable
	}
	if !s.acquireNodeExecSlot(node.ID) {
		return RemoteFileMutationResult{}, ErrNodeExecBusy
	}
	defer s.releaseNodeExecSlot(node.ID)
	payloadB64 := base64.StdEncoding.EncodeToString([]byte(rel))
	rootB64 := base64.StdEncoding.EncodeToString([]byte(remoteWorkspaceRoot(node)))
	py := "import os, base64\n" + remoteDirFDHelperPy + fmt.Sprintf(`
root = os.path.realpath(base64.b64decode(%q).decode('utf-8'))
rel = base64.b64decode(%q).decode('utf-8')
if _USE_DIR_FD:
    dir_fd = _open_dir_in_root(root, rel, create=True)
    os.close(dir_fd)
else:
    target = os.path.realpath(os.path.join(root, rel))
    if target == root or not target.startswith(root.rstrip(os.sep) + os.sep):
        raise SystemExit('PATH_ESCAPE')
    os.makedirs(target, exist_ok=True)
print('OK')
`, rootB64, payloadB64)
	out, execErr := s.executor.Exec(ctx, node, "python", py, 30*time.Second)
	if execErr != nil || out.ExitCode != 0 {
		return RemoteFileMutationResult{}, classifyRemoteFileError("创建远端目录", out, execErr)
	}
	return RemoteFileMutationResult{OK: true, Path: rel, Message: fmt.Sprintf("已创建远端目录「%s」", rel)}, nil
}

// DeletePath 安全删除远端工作区中的指定文件或目录（禁止删除根目录）。
func (s *Service) DeletePath(ctx context.Context, nodeID, relPath string) (RemoteFileMutationResult, error) {
	node, mode, err := s.checkNodeForFileOp(ctx, nodeID)
	if err != nil {
		return RemoteFileMutationResult{}, err
	}
	rel, err := sanitizeRemoteRelPath(relPath, false)
	if err != nil {
		return RemoteFileMutationResult{}, err
	}
	if mode == core.ModeSimulation {
		s.simFilesMu.Lock()
		defer s.simFilesMu.Unlock()
		fs := s.ensureSimNodeFSLocked(node.ID)
		if _, ok := fs[rel]; !ok {
			return RemoteFileMutationResult{}, fmt.Errorf("%w: 目标文件或目录不存在「%s」", ErrFileNotFound, rel)
		}
		delete(fs, rel)
		prefix := rel + "/"
		for k := range fs {
			if strings.HasPrefix(k, prefix) {
				delete(fs, k)
			}
		}
		return RemoteFileMutationResult{OK: true, Path: rel, Message: fmt.Sprintf("已删除「%s」", rel)}, nil
	}
	if s.executor == nil {
		return RemoteFileMutationResult{}, ErrExecutorUnavailable
	}
	if !s.acquireNodeExecSlot(node.ID) {
		return RemoteFileMutationResult{}, ErrNodeExecBusy
	}
	defer s.releaseNodeExecSlot(node.ID)
	payloadB64 := base64.StdEncoding.EncodeToString([]byte(rel))
	rootB64 := base64.StdEncoding.EncodeToString([]byte(remoteWorkspaceRoot(node)))
	py := "import os, shutil, base64\n" + remoteDirFDHelperPy + fmt.Sprintf(`
root = os.path.realpath(base64.b64decode(%q).decode('utf-8'))
rel = base64.b64decode(%q).decode('utf-8')
def _reopen_top_window(start_parent_fd, stack, window):
    top_idx = len(stack) - 1
    keep_from = max(0, top_idx - window + 1)
    cur = start_parent_fd
    start_idx = 0
    for idx in range(top_idx, -1, -1):
        if stack[idx][1] is not None:
            cur = stack[idx][1]
            start_idx = idx + 1
            break
    opened = 0
    temp_fd = None
    try:
        for idx in range(start_idx, top_idx + 1):
            seg = stack[idx][0]
            nxt = os.open(seg, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=cur)
            if temp_fd is not None:
                os.close(temp_fd)
                temp_fd = None
            if idx >= keep_from:
                stack[idx][1] = nxt
                opened += 1
                cur = nxt
            else:
                temp_fd = nxt
                cur = nxt
        return opened
    except BaseException:
        if temp_fd is not None:
            try:
                os.close(temp_fd)
            except OSError:
                pass
        raise
def _rmtree_at(start_parent_fd, root_name):
    max_open = 128
    reopen_window = 64
    first_fd = os.open(root_name, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=start_parent_fd)
    # 栈项：[当前层目录名, 打开的dir_fd或None, 未遍历子项列表或None]
    stack = [[root_name, first_fd, None]]
    open_count = 1
    try:
        while stack:
            frame = stack[-1]
            if frame[1] is None:
                open_count += _reopen_top_window(start_parent_fd, stack, reopen_window)
            dir_fd = frame[1]
            if frame[2] is None:
                frame[2] = list(os.listdir(dir_fd))
            children = frame[2]
            if children:
                child = children.pop()
                cst = os.lstat(child, dir_fd=dir_fd)
                if stat.S_ISDIR(cst.st_mode) and not stat.S_ISLNK(cst.st_mode):
                    if open_count >= max_open:
                        to_close = reopen_window
                        for anc in stack[:-1]:
                            if anc[1] is not None:
                                os.close(anc[1])
                                anc[1] = None
                                open_count -= 1
                                to_close -= 1
                                if to_close <= 0:
                                    break
                    child_fd = os.open(child, os.O_RDONLY | _O_DIRECTORY | _O_NOFOLLOW | _O_CLOEXEC, dir_fd=dir_fd)
                    open_count += 1
                    stack.append([child, child_fd, None])
                else:
                    os.unlink(child, dir_fd=dir_fd)
            else:
                os.close(dir_fd)
                frame[1] = None
                open_count -= 1
                done_name = stack.pop()[0]
                if stack:
                    if stack[-1][1] is None:
                        open_count += _reopen_top_window(start_parent_fd, stack, reopen_window)
                    os.rmdir(done_name, dir_fd=stack[-1][1])
                else:
                    os.rmdir(done_name, dir_fd=start_parent_fd)
    finally:
        for frame in stack:
            if frame[1] is not None:
                try:
                    os.close(frame[1])
                except OSError:
                    pass
if _USE_DIR_FD:
    try:
        parent_fd, leaf = _resolve_parent(root, rel, create_parents=False, follow_final=False)
    except FileNotFoundError:
        raise SystemExit('NOT_FOUND')
    try:
        try:
            st = os.lstat(leaf, dir_fd=parent_fd)
        except FileNotFoundError:
            raise SystemExit('NOT_FOUND')
        if stat.S_ISLNK(st.st_mode):
            os.unlink(leaf, dir_fd=parent_fd)
        elif stat.S_ISDIR(st.st_mode):
            _rmtree_at(parent_fd, leaf)
        else:
            os.unlink(leaf, dir_fd=parent_fd)
    finally:
        os.close(parent_fd)
else:
    raw_target = os.path.normpath(os.path.join(root, rel))
    if raw_target == root or not raw_target.startswith(root.rstrip(os.sep) + os.sep):
        raise SystemExit('PATH_ESCAPE')
    parent_real = os.path.realpath(os.path.dirname(raw_target))
    if parent_real != root and not parent_real.startswith(root.rstrip(os.sep) + os.sep):
        raise SystemExit('PATH_ESCAPE')
    safe_target = os.path.join(parent_real, os.path.basename(raw_target))
    if os.path.islink(safe_target):
        os.unlink(safe_target)
    elif not os.path.exists(safe_target):
        raise SystemExit('NOT_FOUND')
    elif os.path.isdir(safe_target):
        shutil.rmtree(safe_target)
    else:
        os.unlink(safe_target)
print('OK')
`, rootB64, payloadB64)
	out, execErr := s.executor.Exec(ctx, node, "python", py, 30*time.Second)
	if execErr != nil || out.ExitCode != 0 {
		return RemoteFileMutationResult{}, classifyRemoteFileError("删除远端路径", out, execErr)
	}
	return RemoteFileMutationResult{OK: true, Path: rel, Message: fmt.Sprintf("已安全删除远端路径「%s」", rel)}, nil
}
