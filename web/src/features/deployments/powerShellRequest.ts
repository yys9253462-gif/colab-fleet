const literal = (text: string) => "'" + text.replaceAll("'", "''") + "'";

// PowerShell 7 使用原生命令，避免旧版 curl 别名及原生命令行的双引号丢失。
export function powerShellRequest(url: string, key: string, payload: Record<string, unknown>, output?: string, upload?: string) {
  const lines = ["# PowerShell 7", "$uri = " + literal(url),
    "$headers = @{ Authorization = " + literal("Bearer " + key) + " }"];
  const command = "Invoke-RestMethod -Uri $uri -Method Post -Headers $headers -TimeoutSec 1200";
  if (upload) {
    lines.push("$form = @{ model = " + literal(String(payload.model)) +
      "; response_format = " + literal(String(payload.response_format)) +
      "; file = Get-Item -LiteralPath " + literal(upload) + " }");
    lines.push(command + " -Form $form");
  } else {
    lines.push("$body = " + literal(JSON.stringify(payload)));
    lines.push(command + " -ContentType 'application/json; charset=utf-8' -Body $body" +
      (output ? " -OutFile " + literal(output) : ""));
  }
  return lines.join("\n");
}
