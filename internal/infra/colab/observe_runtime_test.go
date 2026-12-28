package colab

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestRuntimeObservationWithoutLocalAlias(t *testing.T) {
	type runtimeObserver interface {
		ObserveRuntime(context.Context, string) (RemoteRuntimeInfo, error)
	}
	if _, ok := any(&CLIProfile{}).(runtimeObserver); !ok {
		t.Fatal("异地 CLI 清单中没有别名，无法按账号和实例读取原有模型与开卡时间")
	}
}

// 完整执行内嵌采集器。只注入虚构的官方清单与只读响应，不加载真实 CLI 或网络环境。
func TestReadOnlyInventoryUsesBoundActivePorts(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil || strings.Contains(python, "WindowsApps") {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("未安装 Python 3")
	}
	const scenario = `
import types, io
ns = types.SimpleNamespace
os.environ.pop("GOOGLE_APPLICATION_CREDENTIALS",None)
os.environ["HOME"]="fixture"
client = ns()
state = ns(client=client)
sys.modules["colab_cli"] = ns()
sys.modules["colab_cli.common"] = ns(state=state)
origin = "https://fixture.colab.dev"
target = ns(endpoint="unit-test",runtime_proxy_info=ns(url=origin, token=""))
client.list_assignments=lambda:[target]
def data(name):
    return {"name":name,"type":"file"}
def table(port):
    return "sl local_address remote_address st\n0: 00000000:%04X 00000000:0000 0A\n"%port
source={
    "/api/status":{"started":"2026-12-01T06:00:00Z"},
    "/api/contents/tmp":[data(s) for s in ["nexus_mm_path_8200.txt","nexus_mm_runner_8200.sh",
     "nexus_strata_path_8300.txt","nexus_strata_runner_8300.sh",
     "nexus_strata_path_8301.txt","nexus_strata_runner_8301.sh",
     "nexus_model_8000.json","nexus_model_8188.json","nexus_model_8070.json","nexus_model_8090.json"]],
    "/api/contents/proc/net/tcp":table(8200)+table(8300)+table(8000)+table(8070),
    "/api/contents/proc/net/tcp6":table(8188),
    "/api/contents/tmp/nexus_mm_path_8200.txt":"/tmp/nexus_mm_models/MiniMaxAI_MiniMax-H3",
    "/api/contents/tmp/nexus_strata_path_8300.txt":"/tmp/nexus_strata_models/DeepSeek-V4-Strata",
    "/api/contents/tmp/nexus_model_8000.json":json.dumps(dict(model="Demo/Chat",runtime_started_at="2026-12-01T06:01:00Z")),
    "/api/contents/tmp/nexus_model_8070.json":"{bad",
    "/api/contents/tmp/nexus_model_8188.json":json.dumps(dict(model="Demo/Image"))
}
calls=[]
class Reader:
    def __enter__(self):return self
    def __exit__(self,*args):pass
    def get(self,url,**kwargs):
        assert url.startswith(origin+"/") and not kwargs["allow_redirects"] and kwargs["stream"]
        path=url[len(origin):]
        calls.append(path)
        assert path in source
        raw=source[path] if path=="/api/status" else {"content":source[path]}
        self.status_code=200
        buf=__import__("io").BytesIO(json.dumps(raw).encode())
        self.raw=ns(read=lambda size,**_:buf.read(size))
        return self
sys.modules['requests']=ns(Session=Reader)
for bad in ([],[target,target],[ns(endpoint="another")]):
    client.list_assignments=lambda:bad
    try:observe("unit-test")
    except ValueError:pass
    else:raise AssertionError("实例不存在或有歧义时仍发起观测")
client.list_assignments=lambda:[target]
target.runtime_proxy_info.url="https://fixture.colab.dev.invalid"
try:observe("unit-test")
except ValueError:pass
else:raise AssertionError("不可信地址")
assert not calls
target.runtime_proxy_info.url=origin
print(json.dumps(observe("unit-test")))
`
	cmd := exec.CommandContext(t.Context(), python, "-I", "-B", "-")
	cmd.Stdin = strings.NewReader(strings.Split(observeRuntimeScript, "if __name__")[0] + scenario)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("隔离读取失败 %s", out)
	}
	got, err := parseObservation(string(out))
	if err != nil || strings.Join(got.Models, ",") != "Demo/Chat,Demo/Image" || strings.Join(got.Slugs, ",") != "MiniMaxAI_MiniMax-H3,DeepSeek-V4-Strata" || got.StartedAt.Sub(got.EstimatedAt).Seconds() != 60 {
		t.Fatalf("未按端口识别有效模型或开卡回执 %+v %v", got, err)
	}
}

func TestRejectUnexpectedRemoteModelData(t *testing.T) {
	for _, name := range []string{"Demo/../test", "Demo/hf_invalid", "/etc/hostname", "Demo/Sk-test", "abc?x=1", "https://example.invalid"} {
		if _, err := parseObservation(`{"models":["` + name + `"],"slugs":[]}`); err == nil {
			t.Errorf("接受了不符合仓库标识的值 %s", name)
		}
	}
}
