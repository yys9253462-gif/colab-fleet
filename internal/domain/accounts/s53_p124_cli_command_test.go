package accounts

import "testing"

// P1-24：托管安装布局下的终端备用登录命令必须切到真实服务用户，并带上服务单元注入的数据目录、CLI 路径与 HOME。
func TestS53P124ServiceTerminalCommand(t *testing.T) {
	id := "cli-0123456789abcdef0123456789abcdef"
	host := cliCommandHost{
		GOOS: "linux", WorkDir: "/opt/colab-nexus-v2", User: "colab-nexus-svc",
		DataDir: "/var/lib/colab-nexus-v2", CLIBin: "/opt/colab-nexus-v2/cli/bin/colab", Home: "/var/lib/colab-nexus-v2",
	}
	want := "cd /opt/colab-nexus-v2 && sudo -u colab-nexus-svc env COLAB_NEXUS_DATA_DIR=/var/lib/colab-nexus-v2 COLAB_NEXUS_CLI_BIN=/opt/colab-nexus-v2/cli/bin/colab HOME=/var/lib/colab-nexus-v2 ./colab-nexus cli-login --environment " + id
	if got := cliTerminalCommand(id, host); got != want {
		t.Fatalf("托管布局命令：\n got=%s\nwant=%s", got, want)
	}
	// 不可安全拼进 shell 的值不生成切换用户命令，退回通用命令。
	for _, bad := range []cliCommandHost{
		{GOOS: "linux", WorkDir: "/opt/colab-nexus-v2", User: "colab nexus", DataDir: host.DataDir, CLIBin: host.CLIBin, Home: host.Home},
		{GOOS: "linux", WorkDir: "/opt/colab-nexus-v2", User: host.User, DataDir: "/var/lib/x;rm -rf /", CLIBin: host.CLIBin, Home: host.Home},
		{GOOS: "linux", WorkDir: "/opt/colab-nexus-v2", User: host.User, DataDir: "data", CLIBin: host.CLIBin, Home: host.Home},
		{GOOS: "linux", WorkDir: "/opt/colab-nexus-v2", User: host.User, DataDir: host.DataDir, CLIBin: "", Home: host.Home},
	} {
		if got := cliTerminalCommand(id, bad); got != "colab-nexus cli-login --environment "+id {
			t.Fatalf("不安全的值被拼进命令：%+v -> %s", bad, got)
		}
	}
	// HOME 缺失时与服务单元一致使用数据目录。
	noHome := host
	noHome.Home = ""
	if got := cliTerminalCommand(id, noHome); got != want {
		t.Fatalf("HOME 缺失：%s", got)
	}
}
