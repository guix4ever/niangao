import ApplicationServices
import Carbon
import CoreGraphics
import Foundation

/// Magic tag stamped into `CGEventField.eventSourceUserData` on every synthetic event injected by Niangao.
/// Any HID event arriving in `CGEventTap` WITHOUT this magic tag is guaranteed to originate from physical user hardware.
let kNiangaoSyntheticMagic: Int64 = 0x534B_5944_4147_5431 // "SKYDAGT1"

final class InputPreemptionEngine {
    private let lock = NSLock()
    private var _isPreempted: Bool = false
    private var _isArmedForMousePreempt: Bool = false
    private var _generation: UInt64 = 0
    private var lastAnchorPoint: CGPoint?
    private var lastPhysicalEscTime: TimeInterval = 0

    /// Tracks currently held synthetic mouse button / modifier keys so emergency preemption immediately releases them (zero stuck keys!).
    private var heldMouseButton: (button: CGMouseButton, upType: CGEventType, point: CGPoint)?
    private var heldModifierKeyCodes: Set<CGKeyCode> = []
    private(set) var lastPreemptReleasedInputs: Bool = false

    private var eventTap: CFMachPort?
    private var runLoopSource: CFRunLoopSource?

    var dryRun: Bool = false
    var syntheticMode: Bool = false
    /// Test hook allowing deterministic verification of `SecureInputFocus` password-field injection blocking.
    var forceSecureInputForTest: Bool = false

    let mousePreemptThresholdPt: CGFloat = 22.0
    let doubleEscWindowSec: TimeInterval = 0.45

    private let onPreempted: (String, CGPoint, Bool) -> Void

    init(onPreempted: @escaping (String, CGPoint, Bool) -> Void) {
        self.onPreempted = onPreempted
    }

    var isPreempted: Bool {
        lock.lock()
        defer { lock.unlock() }
        return _isPreempted
    }

    func resumeControl() {
        lock.lock()
        _isPreempted = false
        _isArmedForMousePreempt = true
        _generation &+= 1
        lastAnchorPoint = CGEvent(source: nil)?.location
        lock.unlock()
    }

    func disarmMousePreempt() {
        lock.lock()
        _isArmedForMousePreempt = false
        lastAnchorPoint = nil
        lock.unlock()
    }

    func startEventTap() -> Bool {
        let mask: CGEventMask =
            (1 << CGEventType.mouseMoved.rawValue) |
            (1 << CGEventType.leftMouseDragged.rawValue) |
            (1 << CGEventType.rightMouseDragged.rawValue) |
            (1 << CGEventType.leftMouseDown.rawValue) |
            (1 << CGEventType.keyDown.rawValue)

        let refcon = Unmanaged.passUnretained(self).toOpaque()
        guard let tap = CGEvent.tapCreate(
            tap: .cgSessionEventTap,
            place: .headInsertEventTap,
            options: .listenOnly,
            eventsOfInterest: mask,
            callback: { _, type, event, userInfo -> Unmanaged<CGEvent>? in
                guard let userInfo = userInfo else { return Unmanaged.passUnretained(event) }
                let engine = Unmanaged<InputPreemptionEngine>.fromOpaque(userInfo).takeUnretainedValue()
                engine.handleObservedEvent(type: type, event: event)
                return Unmanaged.passUnretained(event)
            },
            userInfo: refcon
        ) else {
            return false
        }

        self.eventTap = tap
        let src = CFMachPortCreateRunLoopSource(kCFAllocatorDefault, tap, 0)
        self.runLoopSource = src
        CFRunLoopAddSource(CFRunLoopGetMain(), src, .commonModes)
        CGEvent.tapEnable(tap: tap, enable: true)
        return true
    }

    private func handleObservedEvent(type: CGEventType, event: CGEvent) {
        if type == .tapDisabledByTimeout || type == .tapDisabledByUserInput {
            if let tap = eventTap {
                CGEvent.tapEnable(tap: tap, enable: true)
            }
            return
        }

        let tag = event.getIntegerValueField(.eventSourceUserData)
        if tag == kNiangaoSyntheticMagic {
            return
        }

        let loc = event.location
        if type == .keyDown {
            let keyCode = event.getIntegerValueField(.keyboardEventKeycode)
            if keyCode == 53 {
                let now = ProcessInfo.processInfo.systemUptime
                var shouldTrip = false
                lock.lock()
                if now - lastPhysicalEscTime <= doubleEscWindowSec {
                    if !_isPreempted {
                        _isPreempted = true
                        _isArmedForMousePreempt = false
                        _generation &+= 1
                        shouldTrip = true
                    }
                    lastPhysicalEscTime = 0
                } else {
                    lastPhysicalEscTime = now
                }
                lock.unlock()

                if shouldTrip {
                    let released = releaseAllHeldSyntheticInputs()
                    onPreempted("double_esc", loc, released)
                }
            }
            return
        }

        var shouldTripMouse = false
        lock.lock()
        if _isArmedForMousePreempt && !_isPreempted {
            if type == .leftMouseDown {
                _isPreempted = true
                _isArmedForMousePreempt = false
                _generation &+= 1
                shouldTripMouse = true
            } else if let anchor = lastAnchorPoint {
                let dist = hypot(loc.x - anchor.x, loc.y - anchor.y)
                if dist >= mousePreemptThresholdPt {
                    _isPreempted = true
                    _isArmedForMousePreempt = false
                    _generation &+= 1
                    shouldTripMouse = true
                }
            } else {
                lastAnchorPoint = loc
            }
        }
        lock.unlock()

        if shouldTripMouse {
            let released = releaseAllHeldSyntheticInputs()
            onPreempted("physical_mouse_move", loc, released)
        }
    }

    /// Immediately releases any held synthetic mouse buttons (mid-drag) and clears held modifier keys (`Cmd`, `Shift`, `Opt`, `Ctrl`)
    /// so human preemption can never leave stuck modifiers or stuck drag state in macOS WindowServer!
    @discardableResult
    func releaseAllHeldSyntheticInputs() -> Bool {
        lock.lock()
        let mouseState = heldMouseButton
        let modCodes = heldModifierKeyCodes
        heldMouseButton = nil
        heldModifierKeyCodes.removeAll()
        let hadHeld = (mouseState != nil || !modCodes.isEmpty)
        lastPreemptReleasedInputs = true
        lock.unlock()

        guard !dryRun, AXIsProcessTrusted(), let src = CGEventSource(stateID: .hidSystemState) else {
            return true
        }

        if let ms = mouseState {
            postMouse(source: src, type: ms.upType, point: ms.point, button: ms.button)
        }

        // Explicitly send key-up for any held or standard modifier virtual key codes (Command=55, Shift=56, Option=58, Control=59)
        let codesToClear: Set<CGKeyCode> = hadHeld ? modCodes.union([55, 56, 58, 59]) : [55, 56, 58, 59]
        for code in codesToClear {
            if let up = CGEvent(keyboardEventSource: src, virtualKey: code, keyDown: false) {
                up.flags = []
                up.setIntegerValueField(.eventSourceUserData, value: kNiangaoSyntheticMagic)
                up.post(tap: .cghidEventTap)
            }
        }
        return true
    }

    func triggerSyntheticPreemptForTest(reason: String = "physical_mouse_move") {
        let loc = CGEvent(source: nil)?.location ?? CGPoint(x: 400, y: 300)
        lock.lock()
        _isPreempted = true
        _isArmedForMousePreempt = false
        _generation &+= 1
        lock.unlock()
        let released = releaseAllHeldSyntheticInputs()
        onPreempted(reason, loc, released)
    }

    // MARK: - SecureInputFocus (Password / Keychain / sudo Field Guard)

    /// Checks whether macOS Secure Event Input (`IsSecureEventInputEnabled()`) is active OR the currently focused
    /// Accessibility element is a password field (`AXSecureTextField`), preventing accidental keystroke injection into password prompts!
    func isSecurePasswordInputActive() -> Bool {
        if forceSecureInputForTest {
            return true
        }
        if syntheticMode {
            return false
        }
        if IsSecureEventInputEnabled() {
            return true
        }
        guard AXIsProcessTrusted() else {
            return false
        }
        let sys = AXUIElementCreateSystemWide()
        AXUIElementSetMessagingTimeout(sys, 0.02)
        var focusedRef: CFTypeRef?
        guard AXUIElementCopyAttributeValue(sys, kAXFocusedUIElementAttribute as CFString, &focusedRef) == .success,
              let fObj = focusedRef,
              CFGetTypeID(fObj) == AXUIElementGetTypeID() else {
            return false
        }
        let elem = unsafeBitCast(fObj, to: AXUIElement.self)
        AXUIElementSetMessagingTimeout(elem, 0.02)

        var subroleRef: CFTypeRef?
        if AXUIElementCopyAttributeValue(elem, kAXSubroleAttribute as CFString, &subroleRef) == .success,
           let sr = subroleRef as? String,
           sr == "AXSecureTextField" {
            return true
        }
        var roleRef: CFTypeRef?
        if AXUIElementCopyAttributeValue(elem, kAXRoleAttribute as CFString, &roleRef) == .success,
           let r = roleRef as? String,
           r == "AXSecureTextField" {
            return true
        }
        return false
    }

    // MARK: - Stamped CGEvent Execution

    func execute(_ action: GUIActionSpec) -> Result<Void, Error> {
        lock.lock()
        if _isPreempted {
            lock.unlock()
            return .failure(NSError(domain: "NiangaoDriver", code: 409, userInfo: [
                NSLocalizedDescriptionKey: "preempted by human input; awaiting resume_control"
            ]))
        }
        _isArmedForMousePreempt = true
        let expectedGen = _generation
        lock.unlock()

        // Block keyboard injection into password / SecureInput contexts BEFORE dryRun check so tests verify it deterministically!
        if (action.kind == "type" || action.kind == "key") && isSecurePasswordInputActive() {
            return .failure(NSError(domain: "NiangaoDriver", code: 423, userInfo: [
                NSLocalizedDescriptionKey: "SecureInputFocus: password or secure input field is active; keyboard injection blocked"
            ]))
        }

        if dryRun {
            return .success(())
        }

        if action.kind == "move" && action.physicalMove != true {
            return .success(())
        }

        guard AXIsProcessTrusted() else {
            return .failure(NSError(domain: "NiangaoDriver", code: 403, userInfo: [
                NSLocalizedDescriptionKey: "macOS Accessibility permission not granted (System Settings -> Privacy & Security -> Accessibility)"
            ]))
        }

        guard let src = CGEventSource(stateID: .hidSystemState) else {
            return .failure(NSError(domain: "NiangaoDriver", code: 500, userInfo: [
                NSLocalizedDescriptionKey: "failed to create CGEventSource"
            ]))
        }

        switch action.kind {
        case "move":
            guard let x = action.x, let y = action.y else { return missingCoordError() }
            if action.physicalMove == true {
                let pt = CGPoint(x: x, y: y)
                updateAnchor(pt)
                postMouse(source: src, type: .mouseMoved, point: pt, button: .left)
            }

        case "click":
            guard let x = action.x, let y = action.y else { return missingCoordError() }
            let pt = CGPoint(x: x, y: y)
            updateAnchor(pt)
            postMouse(source: src, type: .mouseMoved, point: pt, button: .left)
            usleep(12_000)
            guard checkGeneration(expectedGen) else { return preemptedMidFlightError() }
            setHeldMouse(button: .left, upType: .leftMouseUp, point: pt)
            postMouse(source: src, type: .leftMouseDown, point: pt, button: .left)
            usleep(18_000)
            clearHeldMouse()
            postMouse(source: src, type: .leftMouseUp, point: pt, button: .left)

        case "double_click":
            guard let x = action.x, let y = action.y else { return missingCoordError() }
            let pt = CGPoint(x: x, y: y)
            updateAnchor(pt)
            postMouse(source: src, type: .mouseMoved, point: pt, button: .left)
            usleep(10_000)
            for clickState: Int64 in [1, 2] {
                guard checkGeneration(expectedGen) else { return preemptedMidFlightError() }
                setHeldMouse(button: .left, upType: .leftMouseUp, point: pt)
                postMouse(source: src, type: .leftMouseDown, point: pt, button: .left, clickCount: clickState)
                usleep(15_000)
                clearHeldMouse()
                postMouse(source: src, type: .leftMouseUp, point: pt, button: .left, clickCount: clickState)
                usleep(25_000)
            }

        case "right_click":
            guard let x = action.x, let y = action.y else { return missingCoordError() }
            let pt = CGPoint(x: x, y: y)
            updateAnchor(pt)
            postMouse(source: src, type: .mouseMoved, point: pt, button: .left)
            usleep(12_000)
            guard checkGeneration(expectedGen) else { return preemptedMidFlightError() }
            setHeldMouse(button: .right, upType: .rightMouseUp, point: pt)
            postMouse(source: src, type: .rightMouseDown, point: pt, button: .right)
            usleep(18_000)
            clearHeldMouse()
            postMouse(source: src, type: .rightMouseUp, point: pt, button: .right)

        case "drag":
            guard let x = action.x, let y = action.y, let toX = action.toX, let toY = action.toY else {
                return missingCoordError()
            }
            let start = CGPoint(x: x, y: y)
            let end = CGPoint(x: toX, y: toY)
            updateAnchor(start)
            postMouse(source: src, type: .mouseMoved, point: start, button: .left)
            usleep(15_000)
            setHeldMouse(button: .left, upType: .leftMouseUp, point: start)
            postMouse(source: src, type: .leftMouseDown, point: start, button: .left)
            let steps = 10
            for i in 1...steps {
                guard checkGeneration(expectedGen) else {
                    clearHeldMouse()
                    postMouse(source: src, type: .leftMouseUp, point: start, button: .left)
                    return preemptedMidFlightError()
                }
                let t = CGFloat(i) / CGFloat(steps)
                let cur = CGPoint(x: start.x + (end.x - start.x) * t, y: start.y + (end.y - start.y) * t)
                updateAnchor(cur)
                setHeldMouse(button: .left, upType: .leftMouseUp, point: cur)
                postMouse(source: src, type: .leftMouseDragged, point: cur, button: .left)
                usleep(14_000)
            }
            clearHeldMouse()
            postMouse(source: src, type: .leftMouseUp, point: end, button: .left)

        case "scroll":
            if let x = action.x, let y = action.y {
                let pt = CGPoint(x: x, y: y)
                updateAnchor(pt)
                postMouse(source: src, type: .mouseMoved, point: pt, button: .left)
                usleep(8_000)
            }
            let dy = action.deltaY ?? -5
            let dx = action.deltaX ?? 0
            if let ev = CGEvent(scrollWheelEvent2Source: src, units: .line, wheelCount: 2, wheel1: dy, wheel2: dx, wheel3: 0) {
                ev.setIntegerValueField(.eventSourceUserData, value: kNiangaoSyntheticMagic)
                ev.post(tap: .cghidEventTap)
            }

        case "type":
            guard let text = action.text, !text.isEmpty else {
                return .failure(NSError(domain: "NiangaoDriver", code: 400, userInfo: [NSLocalizedDescriptionKey: "missing text for type action"]))
            }
            var prevWasSpace = false
            for scalar in text.utf16 {
                guard checkGeneration(expectedGen) else { return preemptedMidFlightError() }
                // PeriodSubstitutionGuard: prevent macOS "Add period with double-space" from corrupting code/flags with two spaces!
                if scalar == 0x0020 && prevWasSpace {
                    usleep(220_000)
                }
                prevWasSpace = (scalar == 0x0020)
                var ch = scalar
                if let down = CGEvent(keyboardEventSource: src, virtualKey: 0, keyDown: true),
                   let up = CGEvent(keyboardEventSource: src, virtualKey: 0, keyDown: false) {
                    down.setIntegerValueField(.eventSourceUserData, value: kNiangaoSyntheticMagic)
                    up.setIntegerValueField(.eventSourceUserData, value: kNiangaoSyntheticMagic)
                    down.keyboardSetUnicodeString(stringLength: 1, unicodeString: &ch)
                    up.keyboardSetUnicodeString(stringLength: 1, unicodeString: &ch)
                    down.post(tap: .cghidEventTap)
                    usleep(6_000)
                    up.post(tap: .cghidEventTap)
                    usleep(6_000)
                }
            }

        case "key":
            guard let keyName = action.key?.lowercased(), let keyCode = Self.lookupKeyCode(keyName) else {
                return .failure(NSError(domain: "NiangaoDriver", code: 400, userInfo: [
                    NSLocalizedDescriptionKey: "unknown or missing key: \(action.key ?? "nil")"
                ]))
            }
            let (flags, modKeyCodes) = Self.parseModifiers(action.modifiers ?? [])
            setHeldModifiers(modKeyCodes)
            if let down = CGEvent(keyboardEventSource: src, virtualKey: keyCode, keyDown: true),
               let up = CGEvent(keyboardEventSource: src, virtualKey: keyCode, keyDown: false) {
                down.flags = flags
                up.flags = []
                down.setIntegerValueField(.eventSourceUserData, value: kNiangaoSyntheticMagic)
                up.setIntegerValueField(.eventSourceUserData, value: kNiangaoSyntheticMagic)
                down.post(tap: .cghidEventTap)
                usleep(15_000)
                up.post(tap: .cghidEventTap)
            }
            clearHeldModifiers()

        default:
            return .failure(NSError(domain: "NiangaoDriver", code: 400, userInfo: [
                NSLocalizedDescriptionKey: "unsupported action kind: \(action.kind)"
            ]))
        }

        return .success(())
    }

    private func setHeldMouse(button: CGMouseButton, upType: CGEventType, point: CGPoint) {
        lock.lock()
        heldMouseButton = (button, upType, point)
        lock.unlock()
    }

    private func clearHeldMouse() {
        lock.lock()
        heldMouseButton = nil
        lock.unlock()
    }

    private func setHeldModifiers(_ codes: Set<CGKeyCode>) {
        lock.lock()
        heldModifierKeyCodes = codes
        lock.unlock()
    }

    private func clearHeldModifiers() {
        lock.lock()
        heldModifierKeyCodes.removeAll()
        lock.unlock()
    }

    private func postMouse(source: CGEventSource, type: CGEventType, point: CGPoint, button: CGMouseButton, clickCount: Int64 = 1) {
        guard let ev = CGEvent(mouseEventSource: source, mouseType: type, mouseCursorPosition: point, mouseButton: button) else {
            return
        }
        ev.setIntegerValueField(.eventSourceUserData, value: kNiangaoSyntheticMagic)
        if type == .leftMouseDown || type == .leftMouseUp || type == .rightMouseDown || type == .rightMouseUp {
            ev.setIntegerValueField(.mouseEventClickState, value: clickCount)
        }
        ev.post(tap: .cghidEventTap)
    }

    private func updateAnchor(_ pt: CGPoint) {
        lock.lock()
        lastAnchorPoint = pt
        lock.unlock()
    }

    private func checkGeneration(_ expected: UInt64) -> Bool {
        lock.lock()
        defer { lock.unlock() }
        return !_isPreempted && _generation == expected
    }

    private func missingCoordError() -> Result<Void, Error> {
        .failure(NSError(domain: "NiangaoDriver", code: 400, userInfo: [NSLocalizedDescriptionKey: "missing x/y coordinates"]))
    }

    private func preemptedMidFlightError() -> Result<Void, Error> {
        .failure(NSError(domain: "NiangaoDriver", code: 409, userInfo: [NSLocalizedDescriptionKey: "aborted mid-action due to human hardware preemption"]))
    }

    private static func parseModifiers(_ mods: [String]) -> (CGEventFlags, Set<CGKeyCode>) {
        var flags: CGEventFlags = []
        var codes: Set<CGKeyCode> = []
        for m in mods.map({ $0.lowercased() }) {
            switch m {
            case "cmd", "command", "meta", "super":
                flags.insert(.maskCommand)
                codes.insert(55)
            case "shift":
                flags.insert(.maskShift)
                codes.insert(56)
            case "alt", "option", "opt":
                flags.insert(.maskAlternate)
                codes.insert(58)
            case "ctrl", "control":
                flags.insert(.maskControl)
                codes.insert(59)
            default: break
            }
        }
        return (flags, codes)
    }

    private static func lookupKeyCode(_ name: String) -> CGKeyCode? {
        let map: [String: CGKeyCode] = [
            "a": 0, "s": 1, "d": 2, "f": 3, "h": 4, "g": 5, "z": 6, "x": 7, "c": 8, "v": 9,
            "b": 11, "q": 12, "w": 13, "e": 14, "r": 15, "y": 16, "t": 17,
            "1": 18, "2": 19, "3": 20, "4": 21, "6": 22, "5": 23, "=": 24, "9": 25, "7": 26,
            "-": 27, "8": 28, "0": 29, "]": 30, "o": 31, "u": 32, "[": 33, "i": 34, "p": 35,
            "return": 36, "enter": 36, "l": 37, "j": 38, "'": 39, "k": 40, ";": 41, "\\": 42,
            ",": 43, "/": 44, "n": 45, "m": 46, ".": 47, "tab": 48, "space": 49, "`": 50,
            "delete": 51, "backspace": 51, "escape": 53, "esc": 53,
            "f5": 96, "f6": 97, "f7": 98, "f3": 99, "f8": 100, "f9": 101, "f11": 103,
            "f10": 109, "f12": 111, "home": 115, "pageup": 116, "forwarddelete": 117,
            "f4": 118, "end": 119, "f2": 120, "pagedown": 121, "f1": 122,
            "left": 123, "arrowleft": 123, "right": 124, "arrowright": 124,
            "down": 125, "arrowdown": 125, "up": 126, "arrowup": 126
        ]
        return map[name]
    }
}
