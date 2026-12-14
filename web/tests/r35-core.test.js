import test from "node:test";
import assert from "node:assert/strict";
import { ref } from "vue";
import * as overlay from "../src/shared/utils/overlayStack.ts";
import { maskEmail } from "../src/shared/utils/format.ts";
import { section,execute,source } from "./r33-setup.js";

test("N34-P1-18 正常 401 仍是鉴权错误，迟到的 401 不影响新登录", async () => {
  for (const stale of [false,true]) {
    let current = "initial", logout=0;
    const client = execute(source("client.ts"), {
      require: () => ({
        safeLocal:{getItem:()=>current}, extractValidationErrors:()=>[], translateHttpError:()=>"需要登录",translateNetworkError:()=>"连接失败"
      }),
      fetch: async () => {
        if (stale) current="next";
        return new Response("{}",{status:401});
      }
    },"apiFetch,onUnauthorized,ApiError");
    client.onUnauthorized(()=>{logout++;current=""});
    await assert.rejects(client.apiFetch("/isolated"),err=> stale ? err.name==="AbortError" : err instanceof client.ApiError && err.status===401);
    assert.equal(logout,stale?0:1);
  }
});

test("34-P1-3 迟到的显卡核对和停机异常不污染后续会话", async () => {
  const notices=[],reconcilingIds=new Set();
  const {reconcileNode,stopNodeMutation}=section("GpuPoolPage.vue","async function reconcileNode", "const keepAliveMutation",{
    useMutation:o=>o,apiFetch:async()=>{throw new DOMException("切换","AbortError")},reconcilingIds,
    invalidateAll:()=>notices.push("刷新"),notifyNodeError:()=>notices.push("报错"),pendingStopNode:ref(),protectedStop:ref(),ApiError:class extends Error {}
  },"reconcileNode,stopNodeMutation");
  const aborted=new DOMException("切换","AbortError");
  await reconcileNode({id:"a"});
  stopNodeMutation.onError(aborted,{node:{id:"a"}});
  stopNodeMutation.onSettled(null,aborted);
  assert.equal(reconcilingIds.size,0);
  assert.deepEqual(notices,[]);
});

test("34-P1-3 已换登录后 OAuth 完成回调不能清空新草稿", async () => {
  let login="old", effects=0;
  const {exchangeMutation}=section("OAuthPkceModal.vue","const exchangeMutation","function backToStepOne",{
    currentLoginMarker:()=>login, stepError:ref(),codeInvalid:ref(),startResult:ref({session_id:"session"}),authCode:ref("sample"),
    step:ref(2),props:{open:true},useMutation:o=>o,apiFetch:async()=>({account:{}}),
    clearPendingOAuth:()=>effects++,emit:()=>effects++,ui:{notify:()=>effects++}
  },"exchangeMutation");
  const receipt=await exchangeMutation.mutationFn();
  login="new";
  exchangeMutation.onSuccess(receipt);
  exchangeMutation.onError(new DOMException("切换","AbortError"));
  assert.equal(effects,0);
});

test("106-01 隐私下保留本机表单校验，隐藏服务端敏感错误",async()=>{
  const formError=ref(""),notices=[];
  const {createMutation}=section("SshNodeModal.vue","class FormValidationError","</script>",{
    useMutation:o=>o,ui:{privacyMask:true,notify:(_,title,detail)=>notices.push(detail)},formError,
    validateAllFields:()=>"name",fieldErrors:{name:"请填写节点名称"},document:{getElementById:()=>null}
  },"createMutation");
  try { await createMutation.mutationFn(); } catch(err){ createMutation.onError(err); }
  assert.equal(formError.value,"请填写节点名称");
  createMutation.onError(Error("example.invalid"));
  assert.doesNotMatch(notices.at(-1),/example/);
});

test("106-02 字号弹层只在自己处于栈顶时消费退出键",()=>{
  const {open,handleKeydown}=section("FontScaleControl.vue","const open =","onMounted(",overlay,"open,handleKeydown");
  open.value=true;
  const modal=Symbol("modal");
  overlay.pushOverlay(modal);
  const esc={key:"Escape",preventDefault(){},stopPropagation(){}};
  handleKeydown(esc);
  assert.equal(open.value,true);
  overlay.removeOverlay(modal);
  handleKeydown(esc);
  assert.equal(open.value,false);
  assert.equal(overlay.hasActiveOverlay(),false);
});

test("46-P2-8 邮箱按 Unicode 字符与后端统一遮罩",()=>{
  for(const [raw,masked] of [["abc","ab"],["甲乙","甲"],["🙂x甲","🙂x"]]){
    assert.equal(maskEmail(raw+"@example.test"),masked+"***@example.test");
  }
  assert.equal(maskEmail("x@@example.test"),"***");
});

test("46-P2-8 被引用的存储号不能改为纯算力号", async()=>{
  const original={id:"a",role:"storage",alias:"A",email:"a@example.test"};
  let writes=0;
  const {saveMutation}=section("AccountFormModal.vue","const saveMutation","</script>",{
    props:{editing:original,storageInUse:true},form:{...original,role:"compute",note:"",proxy_url:""},useMutation:o=>o,apiFetch:async()=>writes++
  },"saveMutation");
  await assert.rejects(async()=>saveMutation.mutationFn(),/存储/);
  assert.equal(writes,0);
});
