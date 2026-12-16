import AppKit
import ApplicationServices
import CoreGraphics
import Foundation

final class DriverDaemon {
    private let socketPath: String
    private let headless: Bool
    private let syntheticFrames: Bool
    private var showLauncherOnStart: Bool

    private let overlay: OverlayController
    private var floatingPanel: FloatingPanelController!
    private var statusItem: NSStatusItem?
    private let axProbe = AXSnapProbe()
    private let elementIndexer = AXElementIndexer()
    private var prevIndexedElements: [IndexedUIElement]?
    private var inputEngine: InputPreemptionEngine!
    private var screenCapturer: ScreenDiffCapturer!
    private var micCapturer: MicAudioCapturer!
    private var udsServer: UDSServer!
    private let actionQueue = DispatchQueue(label: "com.guix4ever.niangao.driver.actions", qos: .userInteractive)

    init(socketPath: String, headless: Bool, syntheticFrames: Bool, initialDryRun: Bool, showLauncher: Bool) {
        self.socketPath = socketPath
        self.headless = headless
        self.syntheticFrames = syntheticFrames
        self.showLauncherOnStart = showLauncher
        self.overlay = OverlayController(headless: headless)
        self.elementIndexer.syntheticMode = syntheticFrames

        if syntheticFrames {
            // Fixture 1: Standard AXButton supporting direct semantic `AXPress` (zero physical mouse movement!)
            // Fixture 2: Custom canvas control that has AX geometry but does NOT support `AXPress` (falls back to `CGEvent`!)
            self.axProbe.mockFixtures = [
                (
                    rect: CGRect(x: 300, y: 200, width: 80, height: 36),
                    role: "AXButton",
                    title: "Submit Order",
                    supportsAXPress: true
                ),
                (
                    rect: CGRect(x: 480, y: 200, width: 90, height: 36),
                    role: "AXButton",
                    title: "Legacy Canvas Btn",
                    supportsAXPress: false
                )
            ]
        }

        self.floatingPanel = FloatingPanelController(
            headless: headless,
            onSubmitGoal: { [weak self] text in
                var ev = DriverEvent(type: "user_goal")
                ev.text = text
                self?.udsServer?.broadcast(ev)
            },
            onConfirmDecision: { [weak self] promptId, approved in
                var ev = DriverEvent(type: "confirm_reply")
                ev.promptId = promptId
                ev.approved = approved
                self?.udsServer?.broadcast(ev)
            }
        )

        self.inputEngine = InputPreemptionEngine { [weak self] reason, pt, released in
            guard let self = self else { return }
            self.overlay.clearAnnotations()
            self.overlay.hideVirtualCursor()
            self.floatingPanel.hideConfirmPrompt()
            self.overlay.updateHUD(text: "⏸ Human Override (\(reason))", state: "preempted")
            var ev = DriverEvent(type: "preempted")
            ev.reason = reason
            ev.cursorX = Double(pt.x)
            ev.cursorY = Double(pt.y)
            ev.releasedModifiers = released
            self.udsServer?.broadcast(ev)
        }
        self.inputEngine.dryRun = initialDryRun
        self.inputEngine.syntheticMode = syntheticFrames

        self.screenCapturer = ScreenDiffCapturer(
            syntheticMode: syntheticFrames,
            onFrame: { [weak self] frameEv in
                guard let self = self else { return }
                var enriched = frameEv
                let (elems, diffStr) = self.elementIndexer.snapshotWithIncrementalDiff(
                    previous: self.prevIndexedElements,
                    screenSize: self.logicalScreenSize()
                )
                self.prevIndexedElements = elems
                enriched.uiElements = elems
                enriched.uiElementsDiff = diffStr
                self.udsServer?.broadcast(enriched)
            },
            onError: { [weak self] msg in
                var ev = DriverEvent(type: "error")
                ev.error = msg
                self?.udsServer?.broadcast(ev)
            }
        )
        self.screenCapturer.logicalScreenSizeProvider = { [weak self] in
            self?.logicalScreenSize() ?? CGSize(width: 1440, height: 900)
        }
        self.screenCapturer.virtualCursorNorm1000Provider = { [weak self] in
            guard let self = self else { return nil }
            let vc = self.overlay.latestCursorSnapshot()
            guard vc.visible == true else { return nil }
            let sz = self.logicalScreenSize()
            let nx = (vc.x / max(1.0, Double(sz.width))) * 1000.0
            let ny = (vc.y / max(1.0, Double(sz.height))) * 1000.0
            return CGPoint(x: nx, y: ny)
        }

        self.micCapturer = MicAudioCapturer(
            onPCMChunk: { [weak self] rate, data in
                var ev = DriverEvent(type: "audio_chunk")
                ev.sampleRate = rate
                ev.pcm16Base64 = data.base64EncodedString()
                self?.udsServer?.broadcast(ev)
            },
            onError: { [weak self] msg in
                var ev = DriverEvent(type: "error")
                ev.error = msg
                self?.udsServer?.broadcast(ev)
            }
        )

        self.udsServer = UDSServer(
            socketPath: socketPath,
            onClientConnected: { [weak self] fd in
                self?.sendHello(to: fd)
                self?.screenCapturer.forceNextKeyframe()
            },
            onCommand: { [weak self] cmd in
                self?.handleCommand(cmd)
            }
        )
    }

    func start() throws {
        overlay.setupOnMainThread()
        floatingPanel.setupOnMainThread(initiallyVisible: showLauncherOnStart)
        setupMenuBarItem()
        if !headless {
            _ = inputEngine.startEventTap()
        }
        try udsServer.start()
        screenCapturer.start()
        // Keep top-right screen 100% clean when idle (no sticky HUD pill!)
        overlay.updateHUD(text: "", state: "idle")

        FileHandle.standardError.write(Data("[niangao-driver] listening on \(socketPath) (headless=\(headless), synthetic=\(syntheticFrames))\n".utf8))
    }

    private func setupMenuBarItem() {
        guard !headless else { return }
        let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
        item.button?.title = "⚡"
        let menu = NSMenu()
        let toggleItem = NSMenuItem(title: "呼出/隐藏指令框 (⌥+Space)", action: #selector(MenuTarget.onToggle), keyEquivalent: "")
        let quitItem = NSMenuItem(title: "退出 NiangaoDriver", action: #selector(MenuTarget.onQuit), keyEquivalent: "q")
        MenuTarget.shared.daemon = self
        toggleItem.target = MenuTarget.shared
        quitItem.target = MenuTarget.shared
        menu.addItem(toggleItem)
        menu.addItem(NSMenuItem.separator())
        menu.addItem(quitItem)
        item.menu = menu
        self.statusItem = item
    }

    func shutdown() {
        micCapturer.stop()
        screenCapturer.stop()
        udsServer.stop()
        DispatchQueue.main.async {
            NSApplication.shared.terminate(nil)
        }
    }

    private func logicalScreenSize() -> CGSize {
        if syntheticFrames {
            return CGSize(width: 640, height: 400) // Matches 1280x800 @ 2x synthetic Retina buffer
        }
        return NSScreen.main?.frame.size ?? CGSize(width: 1440, height: 900)
    }

    private func currentPrivacyScopeLabel() -> String {
        if let wid = screenCapturer.privacyWindowId, wid > 0 {
            return "window:\(wid)"
        }
        if let app = screenCapturer.privacyApp, !app.isEmpty {
            return "app:\(app)"
        }
        return "none"
    }

    private func sendHello(to fd: Int32) {
        let sz = logicalScreenSize()
        let scale = syntheticFrames ? 2.0 : Double(NSScreen.main?.backingScaleFactor ?? 2.0)
        var ev = DriverEvent(type: "hello")
        ev.platform = "darwin"
        ev.ocrBackend = "apple_vision"
        ev.privacyScope = currentPrivacyScopeLabel()
        ev.screenWidth = Int(sz.width)
        ev.screenHeight = Int(sz.height)
        ev.scaleFactor = scale
        ev.permissions = PermissionStatus(
            screenRecording: syntheticFrames ? true : CGPreflightScreenCaptureAccess(),
            accessibility: AXIsProcessTrusted()
        )
        udsServer.send(ev, to: fd)
    }

    private func handleCommand(_ cmd: DriverCommand) {
        switch cmd.cmd {
        case "ping":
            var ev = DriverEvent(type: "pong")
            ev.reqId = cmd.reqId
            ev.ok = true
            udsServer.broadcast(ev)

        case "configure":
            if let cfg = cmd.config {
                if let dry = cfg.dryRun {
                    inputEngine.dryRun = dry
                }
                if let forceSec = cfg.forceSecureInputForTest {
                    inputEngine.forceSecureInputForTest = forceSec
                }
                if let mic = cfg.enableMic {
                    micCapturer.setEnabled(mic)
                }
                if cfg.showLauncher == true {
                    floatingPanel.showLauncher()
                }
                if cfg.clearPrivacy == true {
                    elementIndexer.targetAppFilter = nil
                } else if let pa = cfg.privacyApp {
                    elementIndexer.targetAppFilter = pa.isEmpty ? nil : pa
                }
                screenCapturer.updateConfig(cfg)
            }
            var ev = DriverEvent(type: "action_result")
            ev.reqId = cmd.reqId
            ev.ok = true
            ev.privacyScope = currentPrivacyScopeLabel()
            udsServer.broadcast(ev)

        case "list_windows":
            let t0 = ProcessInfo.processInfo.systemUptime
            let wins = WindowScannerAndPrivacy.listVisibleWindows(
                syntheticMode: syntheticFrames,
                logicalScreenSize: logicalScreenSize()
            )
            let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
            var ev = DriverEvent(type: "action_result")
            ev.reqId = cmd.reqId
            ev.ok = true
            ev.latencyMs = (elapsedMs * 100).rounded() / 100
            ev.privacyScope = currentPrivacyScopeLabel()
            ev.windows = wins
            udsServer.broadcast(ev)

        case "emergency_stop":
            let released = inputEngine.releaseAllHeldSyntheticInputs()
            overlay.clearAnnotations()
            overlay.hideVirtualCursor()
            floatingPanel.hideConfirmPrompt()
            overlay.updateHUD(text: "", state: "idle")
            var ev = DriverEvent(type: "action_result")
            ev.reqId = cmd.reqId
            ev.ok = true
            ev.releasedModifiers = released
            udsServer.broadcast(ev)

        case "toggle_launcher":
            floatingPanel.toggleLauncher()
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "prompt_confirm":
            guard let spec = cmd.confirmPrompt else {
                ack(reqId: cmd.reqId, ok: false, error: "missing confirm_prompt payload", latencyMs: 0)
                return
            }
            floatingPanel.showConfirmPrompt(spec)
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "cancel_confirm":
            floatingPanel.hideConfirmPrompt()
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "synthetic_submit_goal":
            floatingPanel.triggerSyntheticGoalSubmit(cmd.syntheticText ?? "")
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "synthetic_confirm_reply":
            let handled = floatingPanel.triggerSyntheticConfirmDecision(approved: cmd.syntheticApproved ?? false)
            ack(reqId: cmd.reqId, ok: handled, error: handled ? nil : "no active confirm prompt", latencyMs: 0)

        case "crop_roi":
            guard let roiReq = cmd.roi else {
                ack(reqId: cmd.reqId, ok: false, error: "missing roi payload", latencyMs: 0)
                return
            }
            let t0 = ProcessInfo.processInfo.systemUptime
            let sz = logicalScreenSize()
            guard let cropped = screenCapturer.cropHighResROI(req: roiReq, logicalScreenSize: sz) else {
                ack(reqId: cmd.reqId, ok: false, error: "no captured screen buffer available for ROI crop", latencyMs: 0)
                return
            }
            // Show subtle "magnifying glass" highlight on transparent overlay + move AI virtual cursor there
            overlay.updateVirtualCursor(VirtualCursorSpec(
                x: roiReq.x,
                y: roiReq.y,
                label: "🔍 High-Res Inspect",
                color: "#00E5FF",
                visible: true,
                pulse: false
            ))
            overlay.setAnnotations([AnnotationSpec(
                id: "auto-roi-crop-box",
                kind: "box",
                x: cropped.logicalRect.x,
                y: cropped.logicalRect.y,
                w: cropped.logicalRect.w,
                h: cropped.logicalRect.h,
                toX: nil,
                toY: nil,
                label: "🔍 Retina 2x Detail (\(cropped.pixelWidth)×\(cropped.pixelHeight)px)",
                color: "#00E5FF",
                ttlMs: 1400
            )])
            let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: elapsedMs, roiCrop: cropped)

        case "annotate":
            if let anns = cmd.annotations {
                overlay.setAnnotations(anns)
            }
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "clear_annotations":
            overlay.clearAnnotations()
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "annotations_snapshot":
            var ev = DriverEvent(type: "action_result")
            ev.reqId = cmd.reqId
            ev.ok = true
            ev.activeAnnotations = overlay.activeAnnotationsSnapshot()
            udsServer.broadcast(ev)

        case "simulate_window_move":
            if let wm = cmd.windowMove {
                overlay.applyWindowTranslation(windowId: wm.windowId, dx: wm.dx, dy: wm.dy)
            }
            var ev = DriverEvent(type: "action_result")
            ev.reqId = cmd.reqId
            ev.ok = true
            ev.activeAnnotations = overlay.activeAnnotationsSnapshot()
            udsServer.broadcast(ev)

        case "synthetic_mutate_ax":
            elementIndexer.advanceSyntheticMutationForTest()
            screenCapturer.forceNextKeyframe()
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "ocr_locate":
            let t0 = ProcessInfo.processInfo.systemUptime
            guard let cgImg = screenCapturer.snapshotLatestCGImage() else {
                ack(reqId: cmd.reqId, ok: false, error: "no screen frame available for Vision OCR", latencyMs: 0)
                return
            }
            let sz = logicalScreenSize()
            let matches = VisionTextLocator.recognize(
                in: cgImg,
                targetWidth: Double(sz.width),
                targetHeight: Double(sz.height),
                filterSubstring: cmd.ocrQuery,
                fastMode: false
            )
            let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
            var ev = DriverEvent(type: "action_result")
            ev.reqId = cmd.reqId
            ev.ok = true
            ev.latencyMs = (elapsedMs * 100).rounded() / 100
            ev.ocrMatches = matches
            udsServer.broadcast(ev)

        case "virtual_cursor":
            guard let vc = cmd.virtualCursor else {
                ack(reqId: cmd.reqId, ok: false, error: "missing virtual_cursor payload", latencyMs: 0)
                return
            }
            overlay.updateVirtualCursor(vc)
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0, virtualCursor: overlay.latestCursorSnapshot())

        case "ax_probe":
            guard let act = cmd.action, let x = act.x, let y = act.y else {
                ack(reqId: cmd.reqId, ok: false, error: "ax_probe requires action with x and y", latencyMs: 0)
                return
            }
            let t0 = ProcessInfo.processInfo.systemUptime
            let hit = axProbe.probeAndSnap(x: x, y: y)
            let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: elapsedMs, axHit: hit)

        case "list_elements":
            let t0 = ProcessInfo.processInfo.systemUptime
            let elems = elementIndexer.snapshotFrontmostElements(screenSize: logicalScreenSize(), force: true)
            let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
            var ev = DriverEvent(type: "action_result")
            ev.reqId = cmd.reqId
            ev.ok = true
            ev.latencyMs = (elapsedMs * 100).rounded() / 100
            ev.uiElements = elems
            udsServer.broadcast(ev)

        case "status_hud":
            overlay.updateHUD(
                text: cmd.hudText ?? "Niangao Active",
                state: cmd.hudState ?? "streaming"
            )
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "resume_control":
            inputEngine.resumeControl()
            screenCapturer.start()
            overlay.updateHUD(text: "Niangao Active • Control Resumed", state: "streaming")
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "request_permissions":
            let screenOK = CGRequestScreenCaptureAccess()
            let opts = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
            let axOK = AXIsProcessTrustedWithOptions(opts)
            if screenOK {
                screenCapturer.start()
            }
            ack(reqId: cmd.reqId, ok: true, error: "screen=\(screenOK),ax=\(axOK)", latencyMs: 0)

        case "synthetic_test_preempt":
            inputEngine.triggerSyntheticPreemptForTest(reason: "physical_mouse_move")
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)

        case "execute":
            guard var action = cmd.action else {
                ack(reqId: cmd.reqId, ok: false, error: "missing action payload", latencyMs: 0)
                return
            }

            actionQueue.async { [weak self] in
                guard let self = self else { return }
                let t0 = ProcessInfo.processInfo.systemUptime

                if self.inputEngine.isPreempted {
                    self.ack(reqId: cmd.reqId, ok: false, error: "preempted by human input; awaiting resume_control", latencyMs: 0)
                    return
                }

                var axHit: AXHitInfo?
                var handledByAXPress = false
                var usedElementID = false

                // 0. Priority #1: Direct `element_id` lookup from frontmost-window AXElementIndexer (zero pixel guessing!)
                if let eid = action.elementId, eid > 0 {
                    // Ensure index is populated if execute arrived before first frame
                    _ = self.elementIndexer.snapshotFrontmostElements(screenSize: self.logicalScreenSize())
                    let (found, directDone, hit) = self.elementIndexer.resolveAndAct(
                        elementId: eid,
                        actionKind: action.kind,
                        dryRun: self.inputEngine.dryRun
                    )
                    if !found {
                        self.ack(reqId: cmd.reqId, ok: false, error: "element_id #\(eid) not found in active window index", latencyMs: 0)
                        return
                    }
                    usedElementID = true
                    axHit = hit
                    handledByAXPress = directDone
                    if let h = hit {
                        action = Self.withCoordinates(action, x: h.resolvedX, y: h.resolvedY, label: h.title)
                    }
                }

                // 1. Priority #2: Coordinate-based Semantic AXPress + localized AX boundary snap
                let wantSnap = !usedElementID && (action.axSnap ?? true)
                let wantAXPress = !usedElementID && (action.preferAxAction ?? true) && (action.kind == "click")

                if wantAXPress, let origX = action.x, let origY = action.y {
                    let (performed, hit) = self.axProbe.probeAndTryDirectPress(x: origX, y: origY, dryRun: self.inputEngine.dryRun)
                    axHit = hit
                    handledByAXPress = performed
                    if let h = hit, h.snapped && wantSnap {
                        action = Self.withCoordinates(action, x: h.resolvedX, y: h.resolvedY, label: h.title)
                    }
                } else if wantSnap,
                          (action.kind == "click" || action.kind == "double_click" || action.kind == "right_click" || action.kind == "move"),
                          let origX = action.x, let origY = action.y {
                    if let hit = self.axProbe.probeAndSnap(x: origX, y: origY) {
                        axHit = hit
                        if hit.snapped {
                            action = Self.withCoordinates(action, x: hit.resolvedX, y: hit.resolvedY, label: hit.title)
                        }
                    }
                }

                // 2. Always drive the Overlay Virtual AI Cursor smoothly so user sees exact visual intent
                if let tx = action.x, let ty = action.y {
                    let isClick = (action.kind == "click" || action.kind == "double_click" || action.kind == "right_click")
                    let badge = axHit?.title ?? action.targetLabel ?? action.kind
                    self.overlay.updateVirtualCursor(VirtualCursorSpec(
                        x: tx,
                        y: ty,
                        label: handledByAXPress ? "⚡ \(badge)" : badge,
                        color: handledByAXPress ? "#30D158" : "#00E5FF",
                        visible: true,
                        pulse: isClick
                    ))

                    if let frame = axHit?.frame {
                        self.overlay.setAnnotations([AnnotationSpec(
                            id: "auto-ax-snap-frame",
                            kind: "box",
                            x: frame.x,
                            y: frame.y,
                            w: frame.w,
                            h: frame.h,
                            toX: nil,
                            toY: nil,
                            label: "\(axHit?.role ?? "AX"): \(axHit?.title ?? action.kind)",
                            color: "#30D158",
                            ttlMs: 1100
                        )])
                    } else if action.kind == "drag" {
                        self.overlay.setAnnotations([AnnotationSpec(
                            id: "auto-cursor-target",
                            kind: "arrow",
                            x: tx,
                            y: ty,
                            w: nil,
                            h: nil,
                            toX: action.toX,
                            toY: action.toY,
                            label: action.kind,
                            color: "#00E5FF",
                            ttlMs: 1100
                        )])
                    }
                }

                // 3. If `AXPress` already actuated the control directly, skip `CGEvent` completely (physical cursor never moves!)
                if handledByAXPress {
                    if let expected = action.expectText, !expected.isEmpty,
                       let verifyErr = self.verifyPostActionText(expected) {
                        let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
                        self.ack(reqId: cmd.reqId, ok: false, error: verifyErr, latencyMs: elapsedMs, executionMethod: usedElementID ? "element_id_ax_press" : "ax_press", axHit: axHit, virtualCursor: self.overlay.latestCursorSnapshot())
                        return
                    }
                    let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
                    let method = usedElementID ? "element_id_ax_press" : "ax_press"
                    self.overlay.updateHUD(text: "", state: "idle")
                    self.ack(
                        reqId: cmd.reqId,
                        ok: true,
                        error: nil,
                        latencyMs: elapsedMs,
                        executionMethod: method,
                        axHit: axHit,
                        virtualCursor: self.overlay.latestCursorSnapshot()
                    )
                    return
                }

                // 4. Fallback to stamped CGEvent execution (or virtual-only cursor glide on `move`)
                self.overlay.updateHUD(text: "⚡ Executing: \(action.kind)", state: "executing")
                let res = self.inputEngine.execute(action)
                let execMethod: String = (action.kind == "move" && action.physicalMove != true)
                    ? "virtual_cursor"
                    : (self.inputEngine.dryRun ? "cgevent_dry_run" : "cgevent")

                switch res {
                case .success:
                    if let expected = action.expectText, !expected.isEmpty,
                       let verifyErr = self.verifyPostActionText(expected) {
                        let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
                        self.ack(reqId: cmd.reqId, ok: false, error: verifyErr, latencyMs: elapsedMs, executionMethod: execMethod, axHit: axHit, virtualCursor: self.overlay.latestCursorSnapshot())
                        return
                    }
                    let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
                    if !self.inputEngine.isPreempted {
                        self.overlay.updateHUD(text: "", state: "idle")
                    }
                    self.ack(
                        reqId: cmd.reqId,
                        ok: true,
                        error: nil,
                        latencyMs: elapsedMs,
                        executionMethod: execMethod,
                        axHit: axHit,
                        virtualCursor: self.overlay.latestCursorSnapshot()
                    )
                case .failure(let err):
                    let elapsedMs = (ProcessInfo.processInfo.systemUptime - t0) * 1000.0
                    self.ack(
                        reqId: cmd.reqId,
                        ok: false,
                        error: err.localizedDescription,
                        latencyMs: elapsedMs,
                        executionMethod: execMethod,
                        axHit: axHit,
                        virtualCursor: self.overlay.latestCursorSnapshot()
                    )
                }
            }

        case "shutdown":
            ack(reqId: cmd.reqId, ok: true, error: nil, latencyMs: 0)
            shutdown()

        default:
            ack(reqId: cmd.reqId, ok: false, error: "unknown cmd: \(cmd.cmd)", latencyMs: 0)
        }
    }

    private static func withCoordinates(_ action: GUIActionSpec, x: Double, y: Double, label: String?) -> GUIActionSpec {
        return GUIActionSpec(
            kind: action.kind,
            elementId: action.elementId,
            x: x,
            y: y,
            toX: action.toX,
            toY: action.toY,
            text: action.text,
            key: action.key,
            modifiers: action.modifiers,
            deltaX: action.deltaX,
            deltaY: action.deltaY,
            axSnap: action.axSnap,
            preferAxAction: action.preferAxAction,
            physicalMove: action.physicalMove,
            background: action.background,
            targetText: action.targetText,
            ocrIndex: action.ocrIndex,
            targetLabel: label ?? action.targetLabel,
            expectText: action.expectText
        )
    }

    /// Local post-action assertion (`expect_text`): checks active AX elements and on-device Vision OCR (~18ms, 0 LLM tokens)
    /// so a batch aborts immediately if a click failed to switch to the intended chat/tab before typing or pressing Return!
    private func verifyPostActionText(_ expected: String) -> String? {
        usleep(95_000) // Allow target app 95ms to render title/view transition
        let needle = expected.lowercased()
        let elems = elementIndexer.snapshotFrontmostElements(screenSize: logicalScreenSize(), force: true)
        if elems.contains(where: { $0.title.lowercased().contains(needle) }) {
            return nil
        }
        if let cgImg = screenCapturer.snapshotLatestCGImage() {
            let sz = logicalScreenSize()
            let hits = VisionTextLocator.recognize(
                in: cgImg,
                targetWidth: Double(sz.width),
                targetHeight: Double(sz.height),
                filterSubstring: expected,
                fastMode: true
            )
            if !hits.isEmpty {
                return nil
            }
        }
        return "expect_text assertion failed: \(expected) not found on screen after action; batch aborted safely"
    }

    private func ack(
        reqId: String?,
        ok: Bool,
        error: String?,
        latencyMs: Double,
        executionMethod: String? = nil,
        axHit: AXHitInfo? = nil,
        virtualCursor: VirtualCursorSpec? = nil,
        roiCrop: ROICropResult? = nil
    ) {
        var ev = DriverEvent(type: "action_result")
        ev.reqId = reqId
        ev.ok = ok
        ev.error = error
        ev.latencyMs = (latencyMs * 100).rounded() / 100
        ev.executionMethod = executionMethod
        ev.axHit = axHit
        ev.virtualCursor = virtualCursor
        ev.roiCrop = roiCrop
        udsServer.broadcast(ev)
    }
}

final class MenuTarget: NSObject {
    static let shared = MenuTarget()
    weak var daemon: DriverDaemon?

    @objc func onToggle() {
        daemon?.toggleFromMenu()
    }

    @objc func onQuit() {
        daemon?.shutdown()
    }
}

extension DriverDaemon {
    func toggleFromMenu() {
        floatingPanel.toggleLauncher()
    }
}

// MARK: - Entry Point

var socketPath = "/tmp/niangao-driver.sock"
var headless = false
var syntheticFrames = false
var dryRun = false
var showLauncher = true
var analyzeImagePath: String?
var gridOutPath: String?
var findTextQuery: String?

let args = CommandLine.arguments
var idx = 1
while idx < args.count {
    switch args[idx] {
    case "--socket":
        if idx + 1 < args.count {
            socketPath = args[idx + 1]
            idx += 1
        }
    case "--analyze-image":
        if idx + 1 < args.count {
            analyzeImagePath = args[idx + 1]
            idx += 1
        }
    case "--grid-out":
        if idx + 1 < args.count {
            gridOutPath = args[idx + 1]
            idx += 1
        }
    case "--find":
        if idx + 1 < args.count {
            findTextQuery = args[idx + 1]
            idx += 1
        }
    case "--headless":
        headless = true
        showLauncher = false
    case "--no-launcher":
        showLauncher = false
    case "--synthetic-frames":
        syntheticFrames = true
    case "--dry-run":
        dryRun = true
    default:
        break
    }
    idx += 1
}

// Fast one-shot offline image calibration + Vision OCR mode (zero daemon, ~25ms on Apple Neural Engine!)
if let imgPath = analyzeImagePath {
    let url = URL(fileURLWithPath: imgPath)
    guard let src = CGImageSourceCreateWithURL(url as CFURL, nil),
          let cgImg = CGImageSourceCreateImageAtIndex(src, 0, nil) else {
        FileHandle.standardError.write(Data("failed to load image at \(imgPath)\n".utf8))
        exit(1)
    }
    if let outPath = gridOutPath {
        if let jpeg = CalibrationGridRenderer.renderCalibratedJPEG(
            from: cgImg,
            logicalWidth: cgImg.width,
            logicalHeight: cgImg.height,
            cursorPoint: nil,
            majorStep: 100,
            minorStep: 50,
            quality: 0.84
        ) {
            try? jpeg.write(to: URL(fileURLWithPath: outPath))
        }
    }
    let t0 = ProcessInfo.processInfo.systemUptime
    let matches = VisionTextLocator.recognize(
        in: cgImg,
        targetWidth: Double(cgImg.width),
        targetHeight: Double(cgImg.height),
        filterSubstring: findTextQuery,
        fastMode: false
    )
    let ms = ((ProcessInfo.processInfo.systemUptime - t0) * 10000).rounded() / 10
    struct AnalyzeOutput: Codable {
        let imageWidth: Int
        let imageHeight: Int
        let gridSavedTo: String?
        let ocrLatencyMs: Double
        let matches: [OCRTextMatch]
    }
    let out = AnalyzeOutput(
        imageWidth: cgImg.width,
        imageHeight: cgImg.height,
        gridSavedTo: gridOutPath,
        ocrLatencyMs: ms,
        matches: matches
    )
    let enc = JSONEncoder()
    enc.outputFormatting = [.prettyPrinted]
    if let json = try? enc.encode(out) {
        FileHandle.standardOutput.write(json)
        FileHandle.standardOutput.write(Data("\n".utf8))
    }
    exit(0)
}

let app = NSApplication.shared
app.setActivationPolicy(.accessory)

let daemon = DriverDaemon(
    socketPath: socketPath,
    headless: headless,
    syntheticFrames: syntheticFrames,
    initialDryRun: dryRun,
    showLauncher: showLauncher
)

signal(SIGINT, SIG_IGN)
signal(SIGTERM, SIG_IGN)
let sigIntSrc = DispatchSource.makeSignalSource(signal: SIGINT, queue: .main)
sigIntSrc.setEventHandler { daemon.shutdown() }
sigIntSrc.resume()
let sigTermSrc = DispatchSource.makeSignalSource(signal: SIGTERM, queue: .main)
sigTermSrc.setEventHandler { daemon.shutdown() }
sigTermSrc.resume()

do {
    try daemon.start()
} catch {
    FileHandle.standardError.write(Data("[niangao-driver] fatal startup error: \(error.localizedDescription)\n".utf8))
    exit(1)
}

app.run()
