const literal = (text: string) => "'" + text.replaceAll("'", "''") + "'";

export interface PowerShellRequestOptions {
  /** 顶部附加中文说明注释行（不含前置 #） */
  notes?: string[];
  /** 按响应 Content-Type 自动区分 JSON 与原始视频二进制流（video/mp4、video/webm、video/ogg） */
  videoAutoSave?: boolean;
}

// PowerShell 7 使用原生命令，避免旧版 curl 别名及原生命令行的双引号丢失。
export function powerShellRequest(
  url: string,
  key: string,
  payload: Record<string, unknown>,
  output?: string,
  upload?: string,
  options?: PowerShellRequestOptions
) {
  const lines = ["# PowerShell 7"];
  if (options?.notes?.length) {
    for (const note of options.notes) {
      if (note.trim()) lines.push("# " + note.trim());
    }
  }
  lines.push("$uri = " + literal(url));
  lines.push("$headers = @{ Authorization = " + literal("Bearer " + key) + " }");
  const command = "Invoke-RestMethod -Uri $uri -Method Post -Headers $headers -TimeoutSec 1200";
  if (upload) {
    lines.push("$form = @{ model = " + literal(String(payload.model)) +
      "; response_format = " + literal(String(payload.response_format)) +
      "; file = Get-Item -LiteralPath " + literal(upload) + " }");
    lines.push(command + " -Form $form");
  } else if (options?.videoAutoSave) {
    lines.push("$body = " + literal(JSON.stringify(payload)));
    lines.push(
      "$resp = Invoke-WebRequest -Uri $uri -Method Post -Headers $headers -TimeoutSec 1200 -ContentType 'application/json; charset=utf-8' -Body $body"
    );
    lines.push(
      "$ctype = (($resp.Headers['Content-Type'] | Select-Object -First 1) -split ';')[0].Trim().ToLowerInvariant()"
    );
    lines.push("$extMap = @{ 'video/mp4' = 'mp4'; 'video/webm' = 'webm'; 'video/ogg' = 'ogg' }");
    lines.push("if ($extMap.ContainsKey($ctype) -or $ctype.StartsWith('video/') -or $ctype -eq 'application/octet-stream') {");
    lines.push("  $bytes = [byte[]]$resp.RawContentStream.ToArray()");
    lines.push("  $ext = if ($extMap.ContainsKey($ctype)) { $extMap[$ctype] } elseif ($bytes.Length -ge 4 -and $bytes[0] -eq 0x1A -and $bytes[1] -eq 0x45 -and $bytes[2] -eq 0xDF -and $bytes[3] -eq 0xA3) { 'webm' } elseif ($bytes.Length -ge 4 -and $bytes[0] -eq 0x4F -and $bytes[1] -eq 0x67 -and $bytes[2] -eq 0x67 -and $bytes[3] -eq 0x53) { 'ogg' } elseif ($bytes.Length -ge 8 -and $bytes[4] -eq 0x66 -and $bytes[5] -eq 0x74 -and $bytes[6] -eq 0x79 -and $bytes[7] -eq 0x70) { 'mp4' } else { 'bin' }");
    lines.push('  $out = "output.$ext"');
    lines.push("  [System.IO.File]::WriteAllBytes((Join-Path (Get-Location) $out), $bytes)");
    lines.push('  Write-Output "已保存 $out（$ctype）"');
    lines.push("} else {");
    lines.push("  $resp.Content");
    lines.push("}");
  } else {
    lines.push("$body = " + literal(JSON.stringify(payload)));
    lines.push(command + " -ContentType 'application/json; charset=utf-8' -Body $body" +
      (output ? " -OutFile " + literal(output) : ""));
  }
  return lines.join("\n");
}
