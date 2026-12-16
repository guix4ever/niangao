import AppKit
import ApplicationServices
import CoreGraphics
import Foundation

/// Compact interactive UI control summary attached to frames so the VLM selects `element_id` directly
/// instead of guessing pixel coordinates on high-DPI displays.
public struct IndexedUIElement: Codable {
    public let id: Int
    public let role: String
    public let title: String
    /// Normalized [0..1000] center coordinates (matching VLM coordinate space)
    public let normX: Int
    public let normY: Int
    public let frame: LogicalRect

    enum CodingKeys: String, CodingKey {
        case id, role, title, frame
        case normX = "norm_x"
        case normY = "norm_y"
    }
}

private struct LiveElementEntry {
    let spec: IndexedUIElement
    let axElement: AXUIElement?
    let mockSupportsAXPress: Bool
}

/// Performs a strictly bounded, shallow BFS (<15ms budget, max 200 nodes, max 48 controls, never expanding closed menus)
/// on the frontmost window ONLY, and caches live `AXUIElement` handles so `element_id` actions execute with 100% accuracy.
final class AXElementIndexer {
    private let lock = NSLock()
    private var currentEntries: [Int: LiveElementEntry] = [:]
    private var lastSnapshotList: [IndexedUIElement] = []
    private var lastSnapshotPID: pid_t = 0
    private var lastRefreshUptime: TimeInterval = 0
    private var enabledManualAXPIDs: Set<pid_t> = []
    private var syntheticMutationPhase: Int = 0

    /// Minimum interval between AX window walks during rapid video streaming (keeps CPU overhead near zero).
    private let minRefreshIntervalSec: TimeInterval = 0.45
    private let maxVisitedNodes: Int = 220
    private let maxDepth: Int = 7
    private let maxInteractiveElements: Int = 48
    private let wallBudgetSec: TimeInterval = 0.015

    var syntheticMode: Bool = false
    /// Optional target app name/bundle substring so `AXElementIndexer` can index & silently `AXPress` a background app without bringing it forward!
    var targetAppFilter: String?

    private static let interactiveRoles: Set<String> = [
        "AXButton",
        "AXPopUpButton",
        "AXMenuButton",
        "AXMenuItem",
        "AXCheckBox",
        "AXRadioButton",
        "AXLink",
        "AXTab",
        "AXTextField",
        "AXTextArea",
        "AXSearchField",
        "AXComboBox",
        "AXDisclosureTriangle"
    ]

    private static let directPressRoles: Set<String> = [
        "AXButton",
        "AXPopUpButton",
        "AXMenuButton",
        "AXMenuItem",
        "AXCheckBox",
        "AXRadioButton",
        "AXLink",
        "AXTab",
        "AXDisclosureTriangle"
    ]

    /// Never traverse children of closed menu bars/menus (AppKit lazily builds them and can stall the target app).
    private static let skipChildrenRoles: Set<String> = [
        "AXMenuBar",
        "AXMenuBarItem"
    ]

    /// Returns a fresh or recently cached list of interactive elements in the frontmost window.
    func snapshotFrontmostElements(screenSize: CGSize, force: Bool = false) -> [IndexedUIElement] {
        let now = ProcessInfo.processInfo.systemUptime
        lock.lock()
        if !force && (now - lastRefreshUptime) < minRefreshIntervalSec && !lastSnapshotList.isEmpty {
            let cached = lastSnapshotList
            lock.unlock()
            return cached
        }
        lock.unlock()

        if syntheticMode {
            return buildSyntheticElements(screenSize: screenSize, now: now)
        }

        guard AXIsProcessTrusted() else {
            return []
        }

        let targetApp: NSRunningApplication?
        if let filter = targetAppFilter?.trimmingCharacters(in: .whitespacesAndNewlines), !filter.isEmpty {
            let needle = filter.lowercased()
            targetApp = NSWorkspace.shared.runningApplications.first(where: { app in
                app.activationPolicy == .regular && (
                    (app.localizedName?.lowercased().contains(needle) ?? false) ||
                    (app.bundleIdentifier?.lowercased().contains(needle) ?? false)
                )
            }) ?? NSWorkspace.shared.frontmostApplication
        } else {
            targetApp = NSWorkspace.shared.frontmostApplication
        }

        guard let frontApp = targetApp else {
            return []
        }

        // Skip indexing our own overlay/launcher helper daemon if it momentarily holds key focus
        if frontApp.processIdentifier == ProcessInfo.processInfo.processIdentifier {
            lock.lock()
            let cached = lastSnapshotList
            lock.unlock()
            return cached
        }

        let appElem = AXUIElementCreateApplication(frontApp.processIdentifier)
        AXUIElementSetMessagingTimeout(appElem, 0.025)
        assertElectronManualAccessibility(pid: frontApp.processIdentifier, appElem: appElem)

        guard let rootWin = resolveFocusedOrMainWindow(appElem) else {
            return []
        }
        AXUIElementSetMessagingTimeout(rootWin, 0.02)

        let deadline = ProcessInfo.processInfo.systemUptime + wallBudgetSec
        var queue: [(AXUIElement, Int)] = [(rootWin, 0)]
        var qHead = 0
        var visited = 0
        var nextID = 1
        var entries: [Int: LiveElementEntry] = [:]
        var specs: [IndexedUIElement] = []

        let sw = max(1.0, Double(screenSize.width))
        let sh = max(1.0, Double(screenSize.height))
        let screenRect = CGRect(origin: .zero, size: screenSize)

        while qHead < queue.count &&
              visited < maxVisitedNodes &&
              specs.count < maxInteractiveElements &&
              ProcessInfo.processInfo.systemUptime < deadline {
            let (elem, depth) = queue[qHead]
            qHead += 1
            visited += 1

            AXUIElementSetMessagingTimeout(elem, 0.015)
            let role = copyString(elem, kAXRoleAttribute as CFString) ?? ""

            if Self.interactiveRoles.contains(role),
               let frame = copyFrame(elem),
               frame.width >= 6, frame.height >= 6,
               frame.intersects(screenRect) {
                let label = resolveLabel(elem, role: role)
                let isInput = (role == "AXTextField" || role == "AXSearchField" || role == "AXTextArea" || role == "AXComboBox")
                if !label.isEmpty || isInput {
                    let finalTitle = label.isEmpty ? role : label
                    let nx = Int(((Double(frame.midX) / sw) * 1000.0).rounded())
                    let ny = Int(((Double(frame.midY) / sh) * 1000.0).rounded())
                    let id = nextID
                    nextID += 1
                    let spec = IndexedUIElement(
                        id: id,
                        role: role,
                        title: finalTitle,
                        normX: min(1000, max(0, nx)),
                        normY: min(1000, max(0, ny)),
                        frame: LogicalRect(
                            x: Double(frame.origin.x.rounded()),
                            y: Double(frame.origin.y.rounded()),
                            w: Double(frame.size.width.rounded()),
                            h: Double(frame.size.height.rounded())
                        )
                    )
                    specs.append(spec)
                    entries[id] = LiveElementEntry(spec: spec, axElement: elem, mockSupportsAXPress: false)
                }
            }

            if depth < maxDepth && !Self.skipChildrenRoles.contains(role) {
                var childrenRef: CFTypeRef?
                if AXUIElementCopyAttributeValue(elem, kAXChildrenAttribute as CFString, &childrenRef) == .success,
                   let arr = childrenRef as? [AXUIElement] {
                    // Cap fan-out per container so large tables/lists don't blow the node budget
                    let limit = min(arr.count, 36)
                    for i in 0..<limit {
                        queue.append((arr[i], depth + 1))
                    }
                }
            }
        }

        lock.lock()
        currentEntries = entries
        lastSnapshotList = specs
        lastSnapshotPID = frontApp.processIdentifier
        lastRefreshUptime = now
        lock.unlock()
        return specs
    }

    /// Force-enables Accessibility trees in Electron / Chromium apps (Feishu, Chrome, VS Code, Notion, Slack),
    /// which otherwise leave their internal DOM/UI subtrees disabled until an AT client sets `AXManualAccessibility = true`.
    private func assertElectronManualAccessibility(pid: pid_t, appElem: AXUIElement) {
        lock.lock()
        let alreadyEnabled = enabledManualAXPIDs.contains(pid)
        if !alreadyEnabled {
            enabledManualAXPIDs.insert(pid)
        }
        lock.unlock()
        guard !alreadyEnabled else { return }

        _ = AXUIElementSetAttributeValue(appElem, "AXManualAccessibility" as CFString, kCFBooleanTrue)
        _ = AXUIElementSetAttributeValue(appElem, "AXEnhancedUserInterface" as CFString, kCFBooleanTrue)
    }

    /// Captures the frontmost window's interactive elements and computes an incremental diff (`+` added, `~` changed, `-` removed, or `= unchanged`)
    /// against the previous baseline so steady windows consume ~10 tokens instead of re-sending the entire control table.
    func snapshotWithIncrementalDiff(
        previous: [IndexedUIElement]?,
        screenSize: CGSize,
        force: Bool = false
    ) -> (elements: [IndexedUIElement], diff: String) {
        let current = snapshotFrontmostElements(screenSize: screenSize, force: force)
        guard let prev = previous, !prev.isEmpty else {
            return (current, protocolFullFormat(current))
        }

        var prevByKey: [String: IndexedUIElement] = [:]
        var prevByID: [Int: IndexedUIElement] = [:]
        for p in prev {
            prevByKey["\(p.role)|\(p.title)"] = p
            prevByID[p.id] = p
        }

        var lines: [String] = []
        var matchedPrevIDs: Set<Int> = []

        for cur in current {
            let key = "\(cur.role)|\(cur.title)"
            if let old = prevByID[cur.id], old.role == cur.role && old.title == cur.title {
                matchedPrevIDs.insert(old.id)
                if abs(old.normX - cur.normX) >= 4 || abs(old.normY - cur.normY) >= 4 {
                    lines.append("~ #\(cur.id) [\(cur.role)] \"\(cur.title)\" moved -> norm(\(cur.normX),\(cur.normY))")
                }
            } else if let old = prevByKey[key] {
                matchedPrevIDs.insert(old.id)
                if old.id != cur.id || abs(old.normX - cur.normX) >= 4 || abs(old.normY - cur.normY) >= 4 {
                    lines.append("~ #\(cur.id) (was #\(old.id)) [\(cur.role)] \"\(cur.title)\" @ norm(\(cur.normX),\(cur.normY))")
                }
            } else {
                lines.append("+ #\(cur.id) [\(cur.role)] \"\(cur.title)\" @ norm(\(cur.normX),\(cur.normY))")
            }
        }

        for p in prev where !matchedPrevIDs.contains(p.id) {
            lines.append("- #\(p.id) \"\(p.title)\"")
        }

        if lines.isEmpty {
            return (current, "[AX Elements Diff: unchanged (\(current.count) controls)]")
        }
        return (current, "[AX Elements Diff]\n" + lines.joined(separator: "\n"))
    }

    func advanceSyntheticMutationForTest() {
        lock.lock()
        syntheticMutationPhase += 1
        lastRefreshUptime = 0
        lock.unlock()
    }

    private func protocolFullFormat(_ elems: [IndexedUIElement]) -> String {
        guard !elems.isEmpty else { return "" }
        var out = "[Frontmost Window Interactive Elements]\n"
        for e in elems {
            out += "#\(e.id) [\(e.role)] \"\(e.title)\" @ norm(\(e.normX),\(e.normY))\n"
        }
        return out
    }

    /// Resolves an indexed `element_id` to its live coordinates & optionally performs semantic `AXPress` / `AXFocused` directly!
    func resolveAndAct(
        elementId: Int,
        actionKind: String,
        dryRun: Bool
    ) -> (found: Bool, performedDirectly: Bool, hit: AXHitInfo?) {
        let t0 = ProcessInfo.processInfo.systemUptime
        lock.lock()
        let entry = currentEntries[elementId]
        lock.unlock()

        guard let item = entry else {
            return (false, false, nil)
        }

        // Re-read live frame if real AXUIElement exists (handles micro-scrolls since frame capture!)
        var liveRect = item.spec.frame
        if let ax = item.axElement, let fresh = copyFrame(ax), fresh.width >= 4, fresh.height >= 4 {
            liveRect = LogicalRect(
                x: Double(fresh.origin.x.rounded()),
                y: Double(fresh.origin.y.rounded()),
                w: Double(fresh.size.width.rounded()),
                h: Double(fresh.size.height.rounded())
            )
        }

        let cx = (liveRect.x + liveRect.w / 2.0).rounded()
        let cy = (liveRect.y + liveRect.h / 2.0).rounded()
        var didDirectAX = false

        if actionKind == "click" && Self.directPressRoles.contains(item.spec.role) {
            if let ax = item.axElement {
                if dryRun {
                    didDirectAX = true
                } else {
                    var namesRef: CFArray?
                    let actions = (AXUIElementCopyActionNames(ax, &namesRef) == .success ? (namesRef as? [String]) : nil) ?? []
                    if actions.contains(kAXPressAction as String) {
                        didDirectAX = (AXUIElementPerformAction(ax, kAXPressAction as CFString) == .success)
                    } else if actions.contains(kAXPickAction as String) {
                        didDirectAX = (AXUIElementPerformAction(ax, kAXPickAction as CFString) == .success)
                    }
                }
            } else if item.mockSupportsAXPress {
                didDirectAX = true
            }
        } else if actionKind == "type", let ax = item.axElement, !dryRun {
            // Best-effort semantic focus before typing
            _ = AXUIElementSetAttributeValue(ax, kAXFocusedAttribute as CFString, kCFBooleanTrue)
        }

        let us = (ProcessInfo.processInfo.systemUptime - t0) * 1_000_000.0
        let hit = AXHitInfo(
            role: item.spec.role,
            subrole: nil,
            title: item.spec.title,
            frame: liveRect,
            snapped: true,
            originalX: cx,
            originalY: cy,
            resolvedX: cx,
            resolvedY: cy,
            probeLatencyUs: (us * 10).rounded() / 10,
            axActionPerformed: didDirectAX
        )
        return (true, didDirectAX, hit)
    }

    private func buildSyntheticElements(screenSize: CGSize, now: TimeInterval) -> [IndexedUIElement] {
        lock.lock()
        let phase = syntheticMutationPhase
        lock.unlock()

        let sw = max(1.0, Double(screenSize.width))
        let sh = max(1.0, Double(screenSize.height))
        var defs: [(Int, String, String, LogicalRect, Bool)] = [
            (1, "AXSearchField", "全局搜索 (⌘+K)", LogicalRect(x: 40, y: 60 + Double(phase * 20), w: 180, h: 32), false),
            (2, "AXButton", "Submit Order", LogicalRect(x: 300, y: 200, w: 80, h: 36), true),
            (3, "AXButton", "Legacy Canvas Btn", LogicalRect(x: 480, y: 200, w: 90, h: 36), false)
        ]
        if phase > 0 {
            // Simulate dynamic popup button added & #3 removed
            defs.removeAll { $0.0 == 3 }
            defs.append((4, "AXButton", "Confirm Dialog", LogicalRect(x: 320, y: 260, w: 100, h: 36), true))
        }
        var entries: [Int: LiveElementEntry] = [:]
        var specs: [IndexedUIElement] = []
        for (id, role, title, rect, canPress) in defs {
            let cx = rect.x + rect.w / 2.0
            let cy = rect.y + rect.h / 2.0
            let spec = IndexedUIElement(
                id: id,
                role: role,
                title: title,
                normX: Int(((cx / sw) * 1000.0).rounded()),
                normY: Int(((cy / sh) * 1000.0).rounded()),
                frame: rect
            )
            specs.append(spec)
            entries[id] = LiveElementEntry(spec: spec, axElement: nil, mockSupportsAXPress: canPress)
        }
        lock.lock()
        currentEntries = entries
        lastSnapshotList = specs
        lastSnapshotPID = 0
        lastRefreshUptime = now
        lock.unlock()
        return specs
    }

    private func resolveFocusedOrMainWindow(_ appElem: AXUIElement) -> AXUIElement? {
        for attr in [kAXFocusedWindowAttribute as CFString, kAXMainWindowAttribute as CFString] {
            var ref: CFTypeRef?
            if AXUIElementCopyAttributeValue(appElem, attr, &ref) == .success,
               let val = ref,
               CFGetTypeID(val) == AXUIElementGetTypeID() {
                return unsafeBitCast(val, to: AXUIElement.self)
            }
        }
        var winsRef: CFTypeRef?
        if AXUIElementCopyAttributeValue(appElem, kAXWindowsAttribute as CFString, &winsRef) == .success,
           let wins = winsRef as? [AXUIElement],
           let first = wins.first {
            return first
        }
        return nil
    }

    private func resolveLabel(_ elem: AXUIElement, role: String) -> String {
        for attr in [
            kAXTitleAttribute as CFString,
            kAXDescriptionAttribute as CFString,
            kAXPlaceholderValueAttribute as CFString,
            kAXHelpAttribute as CFString
        ] {
            if let s = copyString(elem, attr)?.trimmingCharacters(in: .whitespacesAndNewlines),
               !s.isEmpty {
                return s.count > 48 ? String(s.prefix(48)) : s
            }
        }
        if role == "AXButton" || role == "AXLink" || role == "AXMenuItem" || role == "AXTab" {
            if let v = copyString(elem, kAXValueAttribute as CFString)?.trimmingCharacters(in: .whitespacesAndNewlines),
               !v.isEmpty {
                return v.count > 48 ? String(v.prefix(48)) : v
            }
        }
        return ""
    }

    private func copyString(_ elem: AXUIElement, _ attr: CFString) -> String? {
        var val: CFTypeRef?
        guard AXUIElementCopyAttributeValue(elem, attr, &val) == .success,
              let unwrapped = val else {
            return nil
        }
        return unwrapped as? String
    }

    private func copyFrame(_ elem: AXUIElement) -> CGRect? {
        var posRef: CFTypeRef?
        var sizeRef: CFTypeRef?
        guard AXUIElementCopyAttributeValue(elem, kAXPositionAttribute as CFString, &posRef) == .success,
              AXUIElementCopyAttributeValue(elem, kAXSizeAttribute as CFString, &sizeRef) == .success,
              let pVal = posRef, let sVal = sizeRef,
              CFGetTypeID(pVal) == AXValueGetTypeID(),
              CFGetTypeID(sVal) == AXValueGetTypeID() else {
            return nil
        }
        var pt = CGPoint.zero
        var sz = CGSize.zero
        guard AXValueGetValue(unsafeBitCast(pVal, to: AXValue.self), .cgPoint, &pt),
              AXValueGetValue(unsafeBitCast(sVal, to: AXValue.self), .cgSize, &sz) else {
            return nil
        }
        return CGRect(origin: pt, size: sz)
    }
}
