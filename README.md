# Niangao (年糕)

**Zero-API-key, cross-platform (`macOS` & `Windows`) desktop GUI harness — sticks to any AI Agent via MCP or Skill.**

无需单独配置任何模型 API Key、零 Python/Node 运行时依赖的跨平台桌面操控与屏幕视觉指路手脚。直接复用宿主 Agent（**豆包桌面端、Claude Desktop / Claude Code、OpenAI Codex、Cursor、Trae、OpenClaw、Antigravity** 等）自己的大模型推理，挂载即用。

---

## Why Niangao?

Most open-source desktop MCP tools rely almost exclusively on Accessibility trees (`AXUIElement` / `UIAutomation`) or ask generic VLMs to guess raw screenshot pixels — which breaks immediately on custom-drawn / Qt / Canvas apps (such as WeChat 4.0 or CapCut) and high-DPI scaled Windows laptops (`125%` / `150%`).

Niangao packages a lightweight native execution harness (**Swift `ScreenCaptureKit` + `Vision` on macOS**, **zero-CGO `Win32 / UIA / Windows.Media.Ocr` single `.exe` on Windows**):

- **3-Tier Zero-Guessing Targeting**:
  1. **`element_id` Silent Background Click**: Actuates controls in the background (`AXPress` on macOS, `BM_CLICK` / `PostMessage` on Windows) with **0px physical mouse movement** and without stealing focus.
  2. **`target_text` 1px Built-in Offline OS OCR**: Pass `"target_text": "文件传输助手"` or `"target_text": "发送"` — built-in OS offline OCR (`Apple Vision` on macOS, `Windows.Media.Ocr` on Windows, **0MB model download**) locates the exact 1px center automatically.
  3. **Calibrated Multi-Coordinate Space**: Overlays a `[0..1000]` coordinate ruler grid and accepts `"norm1000"`, `"pixel"` (raw screenshot pixels), or `"logical"` screen points, with automatic `Per-Monitor DPI V2` scaling on Windows.
- **Single-App Privacy Blackout (`privacy_app`)**: Redacts every pixel outside the chosen target application's windows to solid dark slate (`#0B0D12`) before any frame leaves your machine.
- **Capture-Excluded Visual Guide (`niangao_annotate`)**: Draws transparent highlight boxes, arrows, and a 2-second auto-hiding virtual AI cursor (`NSWindow.sharingType = .none` on macOS; `WDA_EXCLUDEFROMCAPTURE` on Windows) to guide users on screen without clicking or feedback loops.
- **Microsecond Safety Gate & Physical Preemption**: `<1µs` Tier-1 safety probe + on-screen confirmation for high-impact actions; touching the physical mouse or double-pressing `Esc` preempts within `<1ms` and automatically releases all held modifier keys.

---

## Quick Install (One Command)

The installer downloads the SHA256-verified native binary into `~/.niangao/bin` and automatically registers the `niangao` Skill into `~/.agents/skills/niangao` (and **豆包桌面端 Doubao Desktop** `.user_skills/niangao` if installed).

### macOS (`Apple Silicon`)
```bash
curl -fsSL https://raw.githubusercontent.com/guix4ever/niangao/main/install.sh | sh
```

### Windows 10 / 11 (`PowerShell`, `x64` & `ARM64`)
```powershell
irm https://raw.githubusercontent.com/guix4ever/niangao/main/install.ps1 | iex
```

### Install via `skills` CLI (Self-Bootstrapping Skill)
```bash
npx skills add guix4ever/niangao
```
> Even if you only install or import the `skills/niangao` folder (for example inside **豆包桌面端 / Doubao Desktop**), `scripts/niangao.sh` and `scripts/niangao.ps1` will **automatically download and SHA256-verify the prebuilt GitHub Release binary on first run**.

---

## Connect to Any Agent

### 1. Doubao Desktop (豆包桌面端 — macOS & Windows)
Run the one-line installer above (which automatically installs into Doubao's `.user_skills/niangao`), or tell Doubao / import `skills/niangao` from `https://github.com/guix4ever/niangao`. Then ask in Agent Mode:
- `“用年糕(niangao)在我屏幕上画个高亮框指一下位置”`
- `“用 niangao 开启微信单窗口隐私涂黑，点文件传输助手发一句测试”`

### 2. Standard `stdio` MCP (Claude Desktop / Cursor / Trae / Antigravity)

**macOS:**
```json
{
  "mcpServers": {
    "niangao": {
      "command": "/Users/<you>/.niangao/bin/niangao",
      "args": ["mcp"]
    }
  }
}
```

**Windows:**
```json
{
  "mcpServers": {
    "niangao": {
      "command": "C:\\Users\\<you>\\.niangao\\bin\\niangao.exe",
      "args": ["mcp"]
    }
  }
}
```

### 3. OpenAI Codex (`~/.codex/config.toml`)
```toml
[mcp_servers.niangao]
command = "niangao"
args = ["mcp"]
```

### 4. Streamable HTTP MCP (for Desktop Containers & Web Agents)
```bash
niangao mcp --http 127.0.0.1:8920 --http-token YOUR_LOCAL_TOKEN
# POST http://127.0.0.1:8920/mcp  |  GET http://127.0.0.1:8920/health
```

---

## MCP & CLI Tools (`8` High-Cohesion Primitives)

| Tool | Description |
|---|---|
| `niangao_list_windows` | List visible windows and toggle `privacy_app` / `privacy_window_id` single-app black-out privacy mask. |
| `niangao_observe` | Capture `[0..1000]` ruler-calibrated screenshot + `#1..#N` interactive controls + optional `find_text` 1px native OCR matches. |
| `niangao_act` | Execute 1 guarded action (`click`, `double_click`, `right_click`, `move`, `drag`, `type`, `key`, `scroll`) via `element_id`, `target_text`, or `norm1000`/`pixel` coords. |
| `niangao_batch` | Run `2..8` predictable steps locally in `<60ms` with per-step `expect_text` verification (`~20ms`, 0 tokens). |
| `niangao_inspect_roi` | Crop a `2x` high-resolution close-up around `(x, y)` for dense text or small icons. |
| `niangao_annotate` | Draw capture-excluded transparent boxes, arrows, labels, or a 2.0s auto-hiding virtual AI cursor without clicking. |
| `niangao_stop` | Emergency stop: clear overlays and immediately release any held modifier or mouse keys. |
| `niangao_doctor` | Report OS, DPI scale factor, Screen Recording & Accessibility permissions, native OCR backend, and safety gate telemetry. |

---

## Build from Source

```bash
# macOS native Swift driver + Go binary
(cd driver-swift && swift build -c release)
mkdir -p bin/NiangaoDriver.app/Contents/MacOS
cp driver-swift/Info.plist bin/NiangaoDriver.app/Contents/Info.plist
cp driver-swift/.build/release/niangao-driver bin/niangao-driver
cp driver-swift/.build/release/niangao-driver bin/NiangaoDriver.app/Contents/MacOS/niangao-driver
codesign --force --deep --sign - --identifier com.guix4ever.niangao.driver bin/NiangaoDriver.app
go build -o bin/niangao ./cmd/niangao

# Windows standalone zero-dependency .exe (cross-compiles from macOS/Linux)
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -o bin/niangao-windows-amd64.exe ./cmd/niangao
CGO_ENABLED=0 GOOS=windows GOARCH=arm64 go build -o bin/niangao-windows-arm64.exe ./cmd/niangao

# Run test suite
go test -race -count=1 ./...
```

## License

MIT © [guix4ever](https://github.com/guix4ever)
