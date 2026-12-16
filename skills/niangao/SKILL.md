---
name: niangao
description: "Zero-API-key cross-platform (macOS & Windows) desktop GUI harness, visual guide overlay, single-app privacy mask, and 1px native offline OCR targeting via Niangao (`niangao_*` MCP tools or bundled `scripts/niangao.sh` / `scripts/niangao.ps1` CLI). Use when operating desktop apps (especially custom-drawn UIs like WeChat or CapCut), drawing highlight boxes/arrows on screen to guide the user, or running fast multi-step GUI combos."
metadata:
  display_name: "年糕 Niangao · 跨平台桌面操控与屏幕指路"
  display_description: "零 API Key、跨 macOS 与 Windows 的桌面精准操控手脚：内置系统离线 OCR 按字直点微信/剪映、透明防截屏画笔指路、后台静默点击与单窗口隐私涂黑。"
---

# Niangao (年糕) — Universal Desktop GUI Harness (macOS & Windows)

Operate native macOS and Windows desktop applications with **zero extra LLM API keys**, silent background clicks, 1px built-in OS offline OCR targeting (`Apple Vision` on macOS / `Windows.Media.Ocr` on Windows), single-app black-out privacy masking, capture-excluded visual guide overlays, and microsecond two-stage safety gating.

## 1. Execution Playbook (Zero Coordinate Guessing)

1. **Isolate Target Window & Redact Privacy (Recommended First Step)**:
   - Call `niangao_list_windows` with `{"privacy_app": "WeChat"}` (or `"Safari"`, `"Chrome"`, etc.).
   - Blacks out all pixels outside that app's windows (`#0B0D12`) before capture and indexes that app's controls even in the background.
2. **Observe Once**:
   - Call `niangao_observe` with `{"draw_grid": true}` (and optional `"find_text": "..."`).
   - Returns `#1..#N` interactive UI controls, a `[0..1000]` ruler-calibrated screenshot, and optional exact 1px OCR matches.
3. **Act in Strict 3-Tier Priority Order**:
   - **Tier 1 (`element_id` — Silent Background Click)**: Pass `"element_id": N` whenever `#N` is listed in `niangao_observe`. Actuates silently in the background (`0px` physical mouse movement).
   - **Tier 2 (`target_text` — Native Offline OS OCR)**: For custom-drawn/Qt/Canvas UIs with empty accessibility trees (e.g. WeChat, CapCut), pass `"target_text": "文件传输助手"` or `"target_text": "发送"`. Built-in OS offline OCR locates the exact 1px center automatically with zero model downloads.
   - **Tier 3 (`x, y` Coordinates)**: Fallback to `"x", "y"` using `"coord_space": "norm1000"` (`[0..1000]` ruler grid, default) or `"coord_space": "pixel"` (raw screenshot pixels).
4. **Batch Combos & Post-Click Verification**:
   - Group predictable sequences (`click -> type -> key "return"`) into `niangao_batch` (`<60ms` local execution, saves 80% screenshot round-trips).
   - Add `"expect_text": "预期标题"` on navigation clicks so mismatches abort locally in `~20ms` before typing or pressing Return.
5. **Visual Guide Mode (`niangao_annotate`)**:
   - When the user asks *"how do I..."* or wants on-screen visual guidance without clicking, draw capture-excluded transparent highlight boxes or arrows (`ttl_ms` auto-expires).

---

## 2. Route A: Native MCP Tools (`niangao` MCP Server)

If `niangao_*` tools are present in your tool list, call them directly:
- `niangao_list_windows`
- `niangao_observe`
- `niangao_act`
- `niangao_batch`
- `niangao_inspect_roi`
- `niangao_annotate`
- `niangao_stop`
- `niangao_doctor`

---

## 3. Route B: Self-Bootstrapping CLI (Doubao Desktop / Claude Code / Codex / Shell Agents)

When MCP is not mounted (e.g. inside **Doubao Desktop Agent Mode** or any Bash/PowerShell agent), run the bundled launcher script inside this Skill directory (`SKILL_DIR` = folder containing this `SKILL.md`). **On first run, if `niangao` is not installed yet, the script automatically downloads and SHA256-verifies the prebuilt binary from GitHub Releases into `~/.niangao/bin`.**

### macOS (Bash / zsh)
```bash
RUN="bash <SKILL_DIR>/scripts/niangao.sh"

# 1. Health & permission check
$RUN doctor

# 2. List windows & enable single-app privacy blackout
$RUN call niangao_list_windows '{"privacy_app":"WeChat"}'

# 3. Observe calibrated screenshot (auto-saved to temp JPEG path) + 1px OCR search
$RUN call niangao_observe '{"draw_grid":true,"find_text":"文件传输助手"}'

# 4. Multi-step combo via 1px native OCR targeting + post-click assertion
$RUN call niangao_batch '{"steps":[
  {"kind":"click","target_text":"文件传输助手","target_label":"切换会话","expect_text":"文件传输助手","settle_ms":120},
  {"kind":"type","text":"你好，年糕发送成功","target_label":"输入框","settle_ms":60},
  {"kind":"key","key":"return","target_label":"发送"}
]}'

# 5. Draw transparent capture-excluded guide box on screen without clicking
$RUN call niangao_annotate '{"annotations":[
  {"id":"step1","kind":"box","x":200,"y":150,"w":180,"h":48,"label":"点这里","color":"#00E5FF","ttl_ms":4500}
]}'
```

### Windows 10 / 11 (PowerShell)
```powershell
$RUN = "<SKILL_DIR>\scripts\niangao.ps1"

powershell -NoProfile -ExecutionPolicy Bypass -File $RUN doctor
powershell -NoProfile -ExecutionPolicy Bypass -File $RUN call niangao_list_windows '{"privacy_app":"WeChat"}'
powershell -NoProfile -ExecutionPolicy Bypass -File $RUN call niangao_act '{"kind":"click","target_text":"文件传输助手","target_label":"文件传输助手"}'
```
