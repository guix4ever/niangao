import AppKit
import Carbon
import Foundation

final class FloatingKeyPanel: NSPanel {
    override var canBecomeKey: Bool { true }
    override var canBecomeMain: Bool { false }
}

/// Spotlight-style macOS floating launcher (`Option + Space`) + on-screen High-Risk Action Confirmation card (`[允许执行]` / `[拒绝]`).
/// Uses `sharingType = .none` so ScreenCaptureKit never captures the floating panel into the VLM stream.
final class FloatingPanelController: NSObject, NSTextFieldDelegate {
    private let headless: Bool
    private var panel: FloatingKeyPanel?
    private var inputField: NSTextField?
    private var confirmContainer: NSView?
    private var confirmTitleLabel: NSTextField?
    private var confirmDetailLabel: NSTextField?

    private var hotKeyRef: EventHotKeyRef?
    private var eventHandlerRef: EventHandlerRef?

    private let lock = NSLock()
    private var activePromptId: String?

    private let onSubmitGoal: (String) -> Void
    private let onConfirmDecision: (String, Bool) -> Void

    init(
        headless: Bool,
        onSubmitGoal: @escaping (String) -> Void,
        onConfirmDecision: @escaping (String, Bool) -> Void
    ) {
        self.headless = headless
        self.onSubmitGoal = onSubmitGoal
        self.onConfirmDecision = onConfirmDecision
        super.init()
    }

    func setupOnMainThread(initiallyVisible: Bool = false) {
        guard !headless, let screen = NSScreen.main else { return }

        let panelW: CGFloat = 560
        let panelH: CGFloat = 56
        let originX = screen.frame.midX - panelW / 2
        let originY = screen.frame.minY + 110 // Lower-center above Dock

        let p = FloatingKeyPanel(
            contentRect: NSRect(x: originX, y: originY, width: panelW, height: panelH),
            styleMask: [.borderless, .nonactivatingPanel],
            backing: .buffered,
            defer: false
        )
        p.isOpaque = false
        p.backgroundColor = .clear
        p.hasShadow = true
        p.level = .floating
        p.sharingType = .none
        p.isMovableByWindowBackground = true
        p.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .transient]

        let vfx = NSVisualEffectView(frame: NSRect(x: 0, y: 0, width: panelW, height: panelH))
        vfx.material = .hudWindow
        vfx.blendingMode = .behindWindow
        vfx.state = .active
        vfx.wantsLayer = true
        vfx.layer?.cornerRadius = 14
        vfx.layer?.masksToBounds = true
        vfx.layer?.borderWidth = 1.2
        vfx.layer?.borderColor = NSColor(calibratedRed: 0.0, green: 0.85, blue: 1.0, alpha: 0.55).cgColor
        vfx.autoresizingMask = [.width, .height]

        // 1. Launcher Input Row (top/bottom anchored carefully)
        let iconLabel = NSTextField(labelWithString: "⚡")
        iconLabel.font = NSFont.systemFont(ofSize: 16)
        iconLabel.frame = NSRect(x: 14, y: 16, width: 24, height: 24)
        vfx.addSubview(iconLabel)

        let tf = NSTextField(frame: NSRect(x: 42, y: 14, width: panelW - 134, height: 28))
        tf.placeholderString = "输入桌面指令，回车发送 (⌥+Space 随时呼出/隐藏)..."
        tf.font = NSFont.systemFont(ofSize: 14, weight: .medium)
        tf.isBordered = false
        tf.drawsBackground = false
        tf.focusRingType = .none
        tf.textColor = .white
        tf.delegate = self
        tf.target = self
        tf.action = #selector(handleEnterPressed)
        vfx.addSubview(tf)

        let sendBtn = NSButton(title: "发送 ⏎", target: self, action: #selector(handleEnterPressed))
        sendBtn.bezelStyle = .rounded
        sendBtn.frame = NSRect(x: panelW - 84, y: 13, width: 72, height: 30)
        vfx.addSubview(sendBtn)

        // 2. Collapsible High-Risk Confirmation Card (shown dynamically above input row when needed)
        let cView = NSView(frame: NSRect(x: 12, y: 58, width: panelW - 24, height: 84))
        cView.wantsLayer = true
        cView.layer?.backgroundColor = NSColor(calibratedRed: 0.28, green: 0.06, blue: 0.06, alpha: 0.92).cgColor
        cView.layer?.cornerRadius = 10
        cView.layer?.borderWidth = 1.2
        cView.layer?.borderColor = NSColor(calibratedRed: 1.0, green: 0.27, blue: 0.23, alpha: 0.9).cgColor
        cView.isHidden = true

        let titleLbl = NSTextField(labelWithString: "⚠️ 高危操作需要确认")
        titleLbl.font = NSFont.systemFont(ofSize: 13, weight: .bold)
        titleLbl.textColor = NSColor(calibratedRed: 1.0, green: 0.45, blue: 0.42, alpha: 1.0)
        titleLbl.frame = NSRect(x: 12, y: 54, width: panelW - 190, height: 20)
        cView.addSubview(titleLbl)

        let detailLbl = NSTextField(wrappingLabelWithString: "")
        detailLbl.font = NSFont.systemFont(ofSize: 12)
        detailLbl.textColor = NSColor(calibratedWhite: 0.92, alpha: 1.0)
        detailLbl.frame = NSRect(x: 12, y: 10, width: panelW - 196, height: 40)
        cView.addSubview(detailLbl)

        let approveBtn = NSButton(title: "允许执行", target: self, action: #selector(handleApproveClicked))
        approveBtn.bezelStyle = .rounded
        approveBtn.keyEquivalent = "\r"
        approveBtn.frame = NSRect(x: panelW - 174, y: 44, width: 72, height: 28)
        cView.addSubview(approveBtn)

        let rejectBtn = NSButton(title: "拒绝", target: self, action: #selector(handleRejectClicked))
        rejectBtn.bezelStyle = .rounded
        rejectBtn.frame = NSRect(x: panelW - 94, y: 44, width: 58, height: 28)
        cView.addSubview(rejectBtn)

        vfx.addSubview(cView)
        p.contentView = vfx

        self.panel = p
        self.inputField = tf
        self.confirmContainer = cView
        self.confirmTitleLabel = titleLbl
        self.confirmDetailLabel = detailLbl

        registerGlobalHotKeyOptionSpace()

        if initiallyVisible {
            showLauncher()
        }
    }

    func toggleLauncher() {
        guard !headless else { return }
        DispatchQueue.main.async {
            guard let p = self.panel else { return }
            if p.isVisible && (self.confirmContainer?.isHidden ?? true) {
                p.orderOut(nil)
            } else {
                self.showLauncher()
            }
        }
    }

    func showLauncher() {
        guard !headless else { return }
        DispatchQueue.main.async {
            guard let p = self.panel else { return }
            p.makeKeyAndOrderFront(nil)
            if let tf = self.inputField {
                p.makeFirstResponder(tf)
            }
        }
    }

    func showConfirmPrompt(_ spec: ConfirmPromptSpec) {
        lock.lock()
        activePromptId = spec.promptId
        lock.unlock()

        guard !headless else { return }
        DispatchQueue.main.async {
            guard let p = self.panel, let cView = self.confirmContainer else { return }
            self.confirmTitleLabel?.stringValue = "⚠️ 高危操作确认 [\(spec.ruleId)]"
            self.confirmDetailLabel?.stringValue = "\(spec.actionSummary) — \(spec.reason)"
            cView.isHidden = false

            var frame = p.frame
            frame.size.height = 152
            p.setFrame(frame, display: true, animate: true)
            p.orderFrontRegardless()
        }
    }

    func hideConfirmPrompt() {
        lock.lock()
        activePromptId = nil
        lock.unlock()

        guard !headless else { return }
        DispatchQueue.main.async {
            guard let p = self.panel, let cView = self.confirmContainer else { return }
            cView.isHidden = true
            var frame = p.frame
            frame.size.height = 56
            p.setFrame(frame, display: true, animate: true)
        }
    }

    /// Headless / automated test hook simulating the user clicking `[允许执行]` or `[拒绝]` on the floating card.
    func triggerSyntheticConfirmDecision(approved: Bool) -> Bool {
        lock.lock()
        guard let pid = activePromptId else {
            lock.unlock()
            return false
        }
        activePromptId = nil
        lock.unlock()

        hideConfirmPrompt()
        onConfirmDecision(pid, approved)
        return true
    }

    /// Headless / automated test hook simulating the user submitting a goal in the floating `Option+Space` bar.
    func triggerSyntheticGoalSubmit(_ text: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return }
        onSubmitGoal(trimmed)
    }

    @objc private func handleEnterPressed() {
        guard let tf = inputField else { return }
        let text = tf.stringValue.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty else { return }
        tf.stringValue = ""
        onSubmitGoal(text)
    }

    @objc private func handleApproveClicked() {
        _ = triggerSyntheticConfirmDecision(approved: true)
    }

    @objc private func handleRejectClicked() {
        _ = triggerSyntheticConfirmDecision(approved: false)
    }

    // Register global `Option + Space` (`kVK_Space = 49`, `optionKey = 2048`) via Carbon Event Manager (no Accessibility required!)
    private func registerGlobalHotKeyOptionSpace() {
        var eventType = EventTypeSpec(
            eventClass: OSType(kEventClassKeyboard),
            eventKind: UInt32(kEventHotKeyPressed)
        )
        let selfPtr = Unmanaged.passUnretained(self).toOpaque()
        InstallEventHandler(
            GetApplicationEventTarget(),
            { _, _, userData -> OSStatus in
                guard let userData = userData else { return noErr }
                let ctrl = Unmanaged<FloatingPanelController>.fromOpaque(userData).takeUnretainedValue()
                ctrl.toggleLauncher()
                return noErr
            },
            1,
            &eventType,
            selfPtr,
            &eventHandlerRef
        )

        let hotKeyID = EventHotKeyID(signature: OSType(0x534B_5944), id: 1) // 'SKYD'
        RegisterEventHotKey(
            UInt32(kVK_Space),
            UInt32(optionKey),
            hotKeyID,
            GetApplicationEventTarget(),
            0,
            &hotKeyRef
        )
    }
}
