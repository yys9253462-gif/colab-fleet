import assert from "node:assert/strict";
import test from "node:test";
import { readFileSync } from "node:fs";

const read = (name) => readFileSync(new URL("../src/features/" + name, import.meta.url), "utf8");

const page = read("training/TrainingPage.vue");
test("大权重使用分块落盘和归档校验，保留服务端文件名", async () => {
  assert.doesNotMatch(page,/await res.blob\(\)/);
  const { writeWeights, archiveName } = await import("../src/features/training/trainingFiles.ts");
  const fallback = "x.safetensors";
  assert.equal(archiveName("attachment; filename*=UTF-8''%E8%AE%AD%E7%BB%83-abc.safetensors",fallback),"训练-abc.safetensors");
  assert.equal(archiveName("attachment; filename*=UTF-8''..%2Funsafe",fallback),fallback);
  const received = [];
  const sink = () => new WritableStream({write(data){received.push(...data)},abort(){received.push("中止")}});
  await writeWeights(new Response(new Uint8Array([1,2,3])),3,sink());
  assert.deepEqual(received,[1,2,3]);
  await assert.rejects(writeWeights(new Response(new Uint8Array([1])),3,sink()),/大小/);
  assert.equal(received.at(-1),"中止");
  await assert.rejects(writeWeights(new Response(new Uint8Array([1,2])),1,sink()),/大小/);
  assert.equal(received.at(-1),"中止");
  assert.match(page,/handleUnauthorizedResponse/);
});
test("录音准备按块处理并禁用重入，外链过滤",()=>{
  assert.match(page,/creating \|\| recording \|\| converting/);
  assert.match(page,/300 \* 1024/);
  assert.match(page,/safeHref\(drive.auth_url\)/);
});
test("长录音按帧分片解码，只读前 15 分钟",async()=>{
  const {encodeWav,pcmChunks} = await import("../src/features/training/audioPrep.ts");
  const input = new Blob([encodeWav(new Float32Array(61*8000),8000)]);
  const chunks = await pcmChunks(input,55);
  assert.ok(chunks.trimmed);
  assert.equal(chunks.files.length,2);
  let count=0;
  for(const file of chunks.files){
    const segment = new DataView(await file.arrayBuffer());
    assert.equal(segment.getUint32(40,true),file.size-44);
    count+=file.size-44;
  }
  assert.equal(count,55*8000*2);
});
test("训练任务可立即选卡，校验内置音色名与超范围进度",async()=>{
  assert.match(page,/watch\(voxNodes,[\s\S]{0,200}immediate: true/);
  const {voiceNameError,progressPercent} = await import("../src/features/training/trainingFiles.ts");
  assert.equal(voiceNameError("训练_甲-1"),"");
  for(const x of ["a b","ALLOY","af_heart","A".repeat(41)]) assert.ok(voiceNameError(x));
  assert.equal(progressPercent(12,10),100);
  assert.equal(progressPercent(-2,10),0);
  assert.match(page,/actionJobs\.value.has\(id\)/);
  assert.match(page,/setPlaygroundDraft/);
});
