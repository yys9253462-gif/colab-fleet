  # 统一采集显卡显存、主模型（累计多分片总字节）与配套 DFlash 草稿权重体积，供无损投机加速与并发槽位决策共享。
  _nexus_gguf_total_weight_bytes() {
    local entry="$1"
    local total=0 fsz=0 b="" of_tok="" suf="" tot_str="" tot_n=0 idx=1 shard=""
    if [ -z "$entry" ] || [ ! -f "$entry" ]; then
      printf '0'
      return 0
    fi
    # 识别标准 llama.cpp 多分片命名（*-NNNNN-of-MMMMM.gguf，兼容大小写 -OF-），遍历同模型全部分片累加真实字节数，
    # 彻底防止仅统计首分片导致 DFlash、双槽、mmproj 与 --n-cpu-moe auto 四道显存防爆守卫被击穿。
    if [[ "$entry" =~ ^(.*)-[0-9]{5}-([Oo][Ff])-([0-9]{5})(\.[Gg][Gg][Uu][Ff])$ ]]; then
      b="${BASH_REMATCH[1]}"
      of_tok="${BASH_REMATCH[2]}"
      tot_str="${BASH_REMATCH[3]}"
      suf="${BASH_REMATCH[4]}"
      tot_n=$((10#$tot_str))
      if [ "$tot_n" -ge 1 ] && [ "$tot_n" -le 256 ]; then
        idx=1
        while [ "$idx" -le "$tot_n" ]; do
          shard="$(printf '%s-%05d-%s-%s%s' "$b" "$idx" "$of_tok" "$tot_str" "$suf")"
          if [ -f "$shard" ] && [ ! -L "$shard" ]; then
            fsz="$(stat -c%s "$shard" 2>/dev/null || wc -c < "$shard" 2>/dev/null || echo 0)"
            fsz="${fsz//[^0-9]/}"
            total=$(( total + ${fsz:-0} ))
          fi
          idx=$(( idx + 1 ))
        done
      fi
    fi
    if [ "$total" -le 0 ]; then
      fsz="$(stat -c%s "$entry" 2>/dev/null || wc -c < "$entry" 2>/dev/null || echo 0)"
      fsz="${fsz//[^0-9]/}"
      total="${fsz:-0}"
    fi
    printf '%s' "$total"
  }
  _gpu_csv="$(nvidia-smi --query-gpu=memory.total,memory.free --format=csv,noheader,nounits 2>/dev/null | head -n 1 || true)"
  _gpu_tot="$(printf '%s' "$_gpu_csv" | awk -F',' '{gsub(/[^0-9]/,"",$1); print $1}')"
  _gpu_free="$(printf '%s' "$_gpu_csv" | awk -F',' '{gsub(/[^0-9]/,"",$2); print $2}')"
  _w_bytes="${NEXUS_LLAMA_MOCK_WEIGHT_BYTES:-}"
  if [ -z "$_w_bytes" ]; then
    _w_bytes="$(_nexus_gguf_total_weight_bytes "$LOCAL_GGUF")"
    if [ -n "${NEXUS_GGUF_WEIGHT_BYTES_FILE:-}" ] && [ -f "$NEXUS_GGUF_WEIGHT_BYTES_FILE" ] && [ ! -L "$NEXUS_GGUF_WEIGHT_BYTES_FILE" ] && [ -O "$NEXUS_GGUF_WEIGHT_BYTES_FILE" ]; then
      _meta_w_bytes="$(cat "$NEXUS_GGUF_WEIGHT_BYTES_FILE" 2>/dev/null || true)"
      _meta_w_bytes="${_meta_w_bytes//[^0-9]/}"
      if [ -n "$_meta_w_bytes" ] && [ "$_meta_w_bytes" -gt "${_w_bytes:-0}" ] 2>/dev/null; then
        _w_bytes="$_meta_w_bytes"
      fi
    fi
  fi
  _w_bytes="${_w_bytes//[^0-9]/}"
  : "${_w_bytes:=0}"
  _w_mib=$(( _w_bytes / 1048576 ))
  _host_offload_mib="${NEXUS_LLAMA_HOST_OFFLOAD_MIB:-0}"
  _host_offload_mib="${_host_offload_mib//[^0-9]/}"
  : "${_host_offload_mib:=0}"
  if [ "$_host_offload_mib" -gt 0 ] && [ "$_w_mib" -gt 0 ]; then
    _raw_w_mib="$_w_mib"
    if [ "$_w_mib" -gt "$_host_offload_mib" ]; then
      _w_mib=$(( _w_mib - _host_offload_mib ))
    else
      _w_mib=0
    fi
    echo "[星穹GGUF] 已扣除常驻系统内存词表分片 ${_host_offload_mib} MiB（磁盘权重 ${_raw_w_mib} MiB -> 显存驻留口径 ${_w_mib} MiB）"
  fi
  _draft_mib=0; _mmproj_mib=0
  if [ -n "$LOCAL_DRAFT" ]; then
    _draft_bytes="${NEXUS_LLAMA_MOCK_DRAFT_BYTES:-$(stat -c%s "$LOCAL_DRAFT" 2>/dev/null || wc -c < "$LOCAL_DRAFT" 2>/dev/null || echo 0)}"
    _draft_bytes="${_draft_bytes//[^0-9]/}"; _draft_mib=$(( ${_draft_bytes:-0} / 1048576 ))
  fi
  if [ -n "$LOCAL_MMPROJ" ]; then
    _mm_bytes="${NEXUS_LLAMA_MOCK_MMPROJ_BYTES:-$(stat -c%s "$LOCAL_MMPROJ" 2>/dev/null || wc -c < "$LOCAL_MMPROJ" 2>/dev/null || echo 0)}"
    _mm_bytes="${_mm_bytes//[^0-9]/}"; _mmproj_mib=$(( ${_mm_bytes:-0} / 1048576 ))
  fi

  # 场景化投机解码判定（支持 DFlash2/DFlash、MTP 外部/内置草稿头及关闭逃生口，均受显存余量守卫）。
  _dflash_active=0; _dflash_type=""; _spec_n_max=""
  _spec_mode="$(printf '%s' "${NEXUS_LLAMA_SPEC_MODE:-}" | tr '[:upper:]' '[:lower:]')"
  if [ -z "$_spec_mode" ]; then
    _dflash_req="$(printf '%s' "${NEXUS_LLAMA_SPEC_DFLASH:-auto}" | tr '[:upper:]' '[:lower:]')"
    case "$_dflash_req" in off|0|false|none) _spec_mode="off" ;; on|1|true) _spec_mode="on" ;; *) _spec_mode="auto" ;; esac
  fi
  if [ "$_spec_mode" != "off" ] && printf "%s" "$LLAMA_HELP" | grep -q -- "--spec-type"; then
    _want_mtp=0
    if [ "$_spec_mode" = "mtp" ] || { [ "$_spec_mode" = "auto" ] && [ "$LOCAL_DRAFT_KIND" = "mtp" ]; }; then
      _want_mtp=1
    fi
    if [ "$_want_mtp" = "1" ]; then
      if printf "%s" "$LLAMA_HELP" | grep -q -- "draft-mtp"; then
        _dflash_type="draft-mtp"; _spec_n_max="${NEXUS_LLAMA_SPEC_DRAFT_N_MAX:-1}"
      fi
    elif [ -n "$LOCAL_DRAFT" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-md|--model-draft|--spec-draft-model)([[:space:]=,]|$)'; then
      if printf "%s" "$LLAMA_HELP" | grep -q -- "draft-dflash2"; then _dflash_type="draft-dflash2"
      elif printf "%s" "$LLAMA_HELP" | grep -q -- "draft-dflash"; then _dflash_type="draft-dflash"
      fi
      _spec_n_max="${NEXUS_LLAMA_SPEC_DRAFT_N_MAX:-15}"
    fi
    if [ -n "$_dflash_type" ]; then
      _dflash_min_headroom=1536
      if [ "$_spec_mode" = "on" ] || [ "$_spec_mode" = "dflash" ] || [ "$_spec_mode" = "mtp" ]; then
        _dflash_min_headroom=512
      fi
      _ncmoe_hint="$(printf '%s' "${NEXUS_LLAMA_N_CPU_MOE:-}" | tr '[:upper:]' '[:lower:]')"
      if [ "$_dflash_type" = "draft-mtp" ] && [ -z "$LOCAL_DRAFT" ] && [ -n "$_ncmoe_hint" ] && [ "$_ncmoe_hint" != "off" ] && [ "$_ncmoe_hint" != "0" ]; then
        # 原生内置 MTP（无外置 -md 文件）零新增权重显存占用，且 MoE 专家层由后续 --n-cpu-moe 按显存自动卸载兜底
        _dflash_active=1
      elif [ -n "$_gpu_free" ] && [ "$_w_mib" -gt 0 ]; then
        _dflash_headroom=$(( _gpu_free - _w_mib - _draft_mib ))
        if [ "$_dflash_headroom" -ge "$_dflash_min_headroom" ]; then
          _dflash_active=1
        else
          if [ "$_dflash_type" = "draft-mtp" ]; then
            echo "[星穹GGUF] 提示：显卡显存余量紧凑（扣除主/草稿权重后仅剩 ${_dflash_headroom} MiB），已自动跳过 MTP 投机加速以保障主模型稳跑"
          else
            echo "[星穹GGUF] 提示：显卡显存余量紧凑（扣除主/草稿权重后仅剩 ${_dflash_headroom} MiB），已自动跳过 DFlash 投机加速以保障主模型稳跑"
          fi
        fi
      else
        _dflash_active=1
      fi
    fi
  fi

  # 按显式覆盖或显卡物理显存余量安全决策并发槽位（-np）与有效总上下文（-c），防止爆显存或切碎大上下文。
  # 自动启用 DFlash 投机加速时优先单槽以最大化单路提速（2.3x~3.1x），显式 parallel_slots 覆盖仍完全尊重。
  _nexus_effective_ctx="${NEXUS_GGUF_CTX:-16384}"
  _nexus_np="1"
  _nexus_raw_np="${NEXUS_LLAMA_PARALLEL:-}"
  case "$_nexus_raw_np" in
    ""|auto|AUTO|0)
      if [ "$_dflash_active" = "0" ] && [ -n "$_gpu_tot" ] && [ -n "$_gpu_free" ] && [ "$_gpu_tot" -ge 48000 ] && [ "$_gpu_free" -ge 40000 ]; then
        _net_free_mib=$(( _gpu_free - _w_mib ))
        if [ "$_nexus_effective_ctx" -ge 2048 ] && [ "$_nexus_effective_ctx" -le 32768 ] && [ "$_net_free_mib" -ge 20480 ]; then
          _nexus_np="2"
          _nexus_effective_ctx=$(( _nexus_effective_ctx * 2 ))
        elif [ "$_nexus_effective_ctx" -gt 32768 ] && [ "$_nexus_effective_ctx" -le 65536 ] && [ "$_net_free_mib" -ge 32768 ]; then
          _nexus_np="2"
          _nexus_effective_ctx=$(( _nexus_effective_ctx * 2 ))
        fi
      fi
      ;;
    *[!0-9]*)
      echo "[星穹GGUF] 警告：忽略非法 NEXUS_LLAMA_PARALLEL 值，已保守回退单槽"
      _nexus_np="1"
      ;;
    *)
      if [ "$_nexus_raw_np" -ge 1 ] && [ "$_nexus_raw_np" -le 16 ]; then
        _nexus_np="$_nexus_raw_np"
      else
        echo "[星穹GGUF] 警告：NEXUS_LLAMA_PARALLEL 越界（允许 1..16），已保守回退单槽"
        _nexus_np="1"
      fi
      ;;
  esac
  LLAMA_EXTRA_FLAGS=("-np" "$_nexus_np")
  echo "[星穹GGUF] 并发槽位与上下文规划：-np=${_nexus_np}，总上下文 -c=${_nexus_effective_ctx}"

  # 先解析期望 KV 缓存精度，确保量化 V 缓存强制要求 -fa on。
  _kv_k=""; _kv_v=""
  _kv_req="$(printf '%s' "${NEXUS_LLAMA_KV_CACHE_TYPE:-auto}" | tr '[:upper:]' '[:lower:]')"
  case "$_kv_req" in
    off|0|false|none) ;;
    q8_0_q4_0|q8_0/q4_0) _kv_k="q8_0"; _kv_v="q4_0" ;;
    auto_128k_q4)
      if [ "$_nexus_effective_ctx" -ge 131072 ]; then _kv_k="q4_0"; _kv_v="q4_0"; else _kv_k="q8_0"; _kv_v="q4_0"; fi ;;
    q8_0|q4_0|q4_1|f16|bf16) _kv_k="$_kv_req"; _kv_v="$_kv_req" ;;
    ""|auto)
      if [ "$_dflash_active" = "1" ] || [ "$_nexus_effective_ctx" -ge 16384 ]; then _kv_k="q8_0"; _kv_v="q8_0"; fi ;;
    *) echo "[星穹GGUF] 警告：忽略非法 NEXUS_LLAMA_KV_CACHE_TYPE 值" ;;
  esac

  # 按 --help 能力探测自动开启闪存注意力（量化 V 缓存将 auto 升级为显式 -fa on；保留 flash_attn=off 逃生口）。
  _fa_enabled=0; _fa_explicit_on=0
  _fa_help="$(printf "%s" "$LLAMA_HELP" | grep -A 2 -E '(^|[[:space:],])(-fa|--flash-attn)([[:space:]=,\[]|$)' || true)"
  if [ -n "$_fa_help" ]; then
    _fa_req="$(printf '%s' "${NEXUS_LLAMA_FLASH_ATTN:-}" | tr '[:upper:]' '[:lower:]')"
    _fa_takes_arg=0
    if printf "%s" "$_fa_help" | grep -qiE '(on\|off|\[on|\{on|\bauto\b)'; then
      _fa_takes_arg=1
    fi
    case "$_kv_v" in
      q4_0|q4_1|q8_0)
        if [ "$_fa_req" = "auto" ]; then
          _fa_req="on"
        fi
        ;;
    esac
    case "$_fa_req" in
      off|0|false)
        if [ "$_fa_takes_arg" = "1" ]; then
          LLAMA_EXTRA_FLAGS+=("-fa" "off")
        fi
        ;;
      auto)
        _fa_enabled=1
        if [ "$_fa_takes_arg" = "1" ]; then LLAMA_EXTRA_FLAGS+=("-fa" "auto"); else LLAMA_EXTRA_FLAGS+=("-fa"); fi ;;
      ""|on|1|true)
        _fa_enabled=1; _fa_explicit_on=1
        if [ "$_fa_takes_arg" = "1" ]; then LLAMA_EXTRA_FLAGS+=("-fa" "on"); else LLAMA_EXTRA_FLAGS+=("-fa"); fi ;;
    esac
  fi

  if [ -n "$_kv_k" ] && [ -n "$_kv_v" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-ctk|--cache-type-k)([[:space:]=,]|$)' && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-ctv|--cache-type-v)([[:space:]=,]|$)'; then
    _v_quant=0
    case "$_kv_v" in q4_0|q4_1|q8_0) _v_quant=1 ;; esac
    if [ "$_fa_enabled" = "1" ] && { [ "$_v_quant" = "0" ] || [ "$_fa_explicit_on" = "1" ]; }; then
      LLAMA_EXTRA_FLAGS+=("-ctk" "$_kv_k" "-ctv" "$_kv_v")
    else
      echo "[星穹GGUF] 提示：量化 V 缓存需开启 -fa on，当前未启用显式闪存注意力，已安全跳过 KV 量化"
    fi
  fi

  # 挂载投机解码（DFlash2/DFlash 或 MTP）与可选视觉投影/无审查 LoRA，并按需扫描最小可行 --n-cpu-moe N。
  if [ "$_dflash_active" = "1" ]; then
    if [ -n "$LOCAL_DRAFT" ]; then
      LLAMA_EXTRA_FLAGS+=("-md" "$LOCAL_DRAFT")
      if printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-ngld|--n-gpu-layers-draft|--spec-draft-ngl)([[:space:]=,]|$)'; then
        LLAMA_EXTRA_FLAGS+=("-ngld" "$NEXUS_GGUF_NGL")
      fi
    fi
    LLAMA_EXTRA_FLAGS+=("--spec-type" "$_dflash_type")
    if [ -n "$_spec_n_max" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])--spec-draft-n-max([[:space:]=,]|$)'; then
      LLAMA_EXTRA_FLAGS+=("--spec-draft-n-max" "$_spec_n_max")
    fi
    echo "[星穹GGUF] 已自动启用无损投机加速：${_dflash_type}（草稿权重 $(basename "${LOCAL_DRAFT:-内置MTP}")，n_max=${_spec_n_max:-默认}）"
  fi
  if [ -n "$LOCAL_MMPROJ" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-mm|--mmproj)([[:space:]=,]|$)'; then
    if [ -z "$_gpu_free" ] || [ "$_w_mib" -le 0 ] || [ $(( _gpu_free - _w_mib - _draft_mib - _mmproj_mib )) -ge 768 ]; then
      LLAMA_EXTRA_FLAGS+=("--mmproj" "$LOCAL_MMPROJ")
      echo "[星穹GGUF] 已挂载多模态视觉投影：$(basename "$LOCAL_MMPROJ")"
    else
      echo "[星穹GGUF] 提示：显卡显存余量紧凑，已跳过视觉投影 $(basename "$LOCAL_MMPROJ") 以优先保障主模型运行"
    fi
  fi
  if [ -n "$LOCAL_LORA" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])--lora([[:space:]=,]|$)'; then
    LLAMA_EXTRA_FLAGS+=("--lora" "$LOCAL_LORA")
    echo "[星穹GGUF] 已挂载无审查 LoRA 适配器：$(basename "$LOCAL_LORA")"
  fi
  _ncmoe_req="$(printf '%s' "${NEXUS_LLAMA_N_CPU_MOE:-}" | tr '[:upper:]' '[:lower:]')"
  if [ -n "$_ncmoe_req" ] && [ "$_ncmoe_req" != "off" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-ncmoe|--n-cpu-moe)([[:space:]=,]|$)'; then
    case "$_ncmoe_req" in
      auto)
        if [ -n "$_gpu_free" ] && [ "$_w_mib" -gt 0 ]; then
          _tot_l="${NEXUS_LLAMA_TOTAL_LAYERS:-40}"; _tot_l="${_tot_l//[^0-9]/}"
          if [ "${_tot_l:-0}" -le 0 ]; then _tot_l=40; fi
          _kv_rate=24
          if [ "$_kv_v" = "q4_0" ]; then _kv_rate=18; fi
          if [ "$_kv_k" = "f16" ] || [ -z "$_kv_k" ]; then _kv_rate=36; fi
          _est_kv_mib=$(( (_nexus_effective_ctx * _nexus_np / 1024) * _kv_rate ))
          _need_mib=$(( _w_mib + _draft_mib + _mmproj_mib + _est_kv_mib + 1024 ))
          _layer_mib=$(( (_w_mib * 85) / (100 * _tot_l) ))
          if [ "$_layer_mib" -lt 64 ]; then _layer_mib=64; fi
          _pick_n=0
          while [ "$_pick_n" -lt "$_tot_l" ] && [ $(( _need_mib - _pick_n * _layer_mib )) -gt "$_gpu_free" ]; do
            _pick_n=$(( _pick_n + 1 ))
          done
          if [ "$_pick_n" -gt 0 ]; then
            LLAMA_EXTRA_FLAGS+=("--n-cpu-moe" "$_pick_n")
            echo "[星穹GGUF] MoE 显存紧凑，自动扫描最小可行卸载层数：--n-cpu-moe ${_pick_n}/${_tot_l}"
          else
            echo "[星穹GGUF] MoE 全层可驻留显存（--n-cpu-moe 最小可行 N=0，全 GPU 满速）"
          fi
        fi ;;
      *[!0-9]*) echo "[星穹GGUF] 警告：忽略非法 NEXUS_LLAMA_N_CPU_MOE 值" ;;
      *)
        if [ "$_ncmoe_req" -ge 1 ] && [ "$_ncmoe_req" -le 128 ]; then
          LLAMA_EXTRA_FLAGS+=("--n-cpu-moe" "$_ncmoe_req")
        fi ;;
    esac
  fi
