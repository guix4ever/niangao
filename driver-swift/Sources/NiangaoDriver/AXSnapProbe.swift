import ApplicationServices
import CoreGraphics
import Foundation

public struct AXProbeResolution {
    public var hit: AXHitInfo
    fileprivate let element: AXUIElement?
    fileprivate let mockSupportsAXPress: Bool
}

/// Localized point-only Accessibility probe & semantic actuator (`AXUIElementCopyElementAtPosition` + `AXPress`).
/// Never traverses the full Accessibility tree (`AXChildren` is NEVER read), keeping lookup cost <0.5ms.
final class AXSnapProbe {
    private let systemWide = AXUIElementCreateSystemWide()
    /// Deterministic mock fixtures for headless unit/E2E tests (`supportsAXPress` tests both AXPress direct & CGEvent fallback!).
    var mockFixtures: [(rect: CGRect, role: String, title: String, supportsAXPress: Bool)] = []
    private(set) var mockPressCount: Int = 0

    private static let snapEligibleRoles: Set<String> = [
        "AXButton",
        "AXPopUpButton",
        "AXMenuButton",
        "AXMenuItem",
        "AXMenuBarItem",
        "AXCheckBox",
        "AXRadioButton",
        "AXLink",
        "AXTab",
        "AXTextField",
        "AXSearchField",
        "AXComboBox",
        "AXDisclosureTriangle",
        "AXIncrementor",
        "AXSlider",
        "AXColorWell"
    ]

    /// Controls where `AXPress` / `AXPick` semantic actuation is safe and reliable without warping the physical mouse.
    private static let directPressRoles: Set<String> = [
        "AXButton",
        "AXPopUpButton",
        "AXMenuButton",
        "AXMenuItem",
        "AXMenuBarItem",
        "AXCheckBox",
        "AXRadioButton",
        "AXLink",
        "AXTab",
        "AXDisclosureTriangle"
    ]

    private static let leafDecoratorRoles: Set<String> = [
        "AXStaticText",
        "AXImage",
        "AXIcon"
    ]

    private let maxSnapWidth: CGFloat = 360.0
    private let maxSnapHeight: CGFloat = 96.0
    private let nearMissOffsets: [(CGFloat, CGFloat)] = [
        (0, 0), (-10, 0), (10, 0), (0, -10), (0, 10)
    ]

    init() {
        AXUIElementSetMessagingTimeout(systemWide, 0.04)
    }

    func probeAndSnap(x: Double, y: Double) -> AXHitInfo? {
        return resolveAtPoint(x: x, y: y)?.hit
    }

    /// Attempts direct semantic `AXPress` / `AXPick` actuation first (zero physical mouse movement, zero focus steal).
    /// Returns `(performedDirectly, hitInfo)`. If `performedDirectly == false`, the caller seamlessly falls back to `CGEvent`.
    func probeAndTryDirectPress(x: Double, y: Double, dryRun: Bool) -> (performed: Bool, hit: AXHitInfo?) {
        guard var res = resolveAtPoint(x: x, y: y) else {
            return (false, nil)
        }

        // 1. Mock headless test path
        if res.element == nil {
            if res.mockSupportsAXPress && Self.directPressRoles.contains(res.hit.role) {
                if !dryRun {
                    mockPressCount += 1
                }
                res.hit.axActionPerformed = true
                return (true, res.hit)
            }
            res.hit.axActionPerformed = false
            return (false, res.hit)
        }

        // 2. Live macOS Accessibility semantic press path
        guard let elem = res.element,
              Self.directPressRoles.contains(res.hit.role) else {
            res.hit.axActionPerformed = false
            return (false, res.hit)
        }

        let actions = copyActionNames(elem)
        let chosenAction: String?
        if actions.contains(kAXPressAction as String) {
            chosenAction = kAXPressAction as String
        } else if actions.contains(kAXPickAction as String) {
            chosenAction = kAXPickAction as String
        } else {
            chosenAction = nil
        }

        guard let actName = chosenAction else {
            res.hit.axActionPerformed = false
            return (false, res.hit)
        }

        if dryRun {
            res.hit.axActionPerformed = true
            return (true, res.hit)
        }

        let err = AXUIElementPerformAction(elem, actName as CFString)
        if err == .success {
            res.hit.axActionPerformed = true
            return (true, res.hit)
        }

        res.hit.axActionPerformed = false
        return (false, res.hit)
    }

    private func resolveAtPoint(x: Double, y: Double) -> AXProbeResolution? {
        let t0 = ProcessInfo.processInfo.systemUptime
        let pt = CGPoint(x: x, y: y)

        for fixture in mockFixtures {
            let expanded = fixture.rect.insetBy(dx: -14, dy: -14)
            if expanded.contains(pt) {
                let (rx, ry, didSnap) = Self.computeSnapPoint(
                    point: pt,
                    frame: fixture.rect,
                    role: fixture.role,
                    maxW: maxSnapWidth,
                    maxH: maxSnapHeight
                )
                let us = (ProcessInfo.processInfo.systemUptime - t0) * 1_000_000.0
                let hit = AXHitInfo(
                    role: fixture.role,
                    subrole: nil,
                    title: fixture.title,
                    frame: LogicalRect(
                        x: Double(fixture.rect.origin.x),
                        y: Double(fixture.rect.origin.y),
                        w: Double(fixture.rect.size.width),
                        h: Double(fixture.rect.size.height)
                    ),
                    snapped: didSnap,
                    originalX: x,
                    originalY: y,
                    resolvedX: rx,
                    resolvedY: ry,
                    probeLatencyUs: (us * 10).rounded() / 10,
                    axActionPerformed: nil
                )
                return AXProbeResolution(hit: hit, element: nil, mockSupportsAXPress: fixture.supportsAXPress)
            }
        }

        guard AXIsProcessTrusted() else {
            return nil
        }

        var bestElement: AXUIElement?
        var bestRole: String = ""
        var bestFrame: CGRect?

        for (idx, (dx, dy)) in nearMissOffsets.enumerated() {
            let probeX = Float(pt.x + dx)
            let probeY = Float(pt.y + dy)
            var hit: AXUIElement?
            let err = AXUIElementCopyElementAtPosition(systemWide, probeX, probeY, &hit)
            guard err == .success, let rawElem = hit else { continue }
            AXUIElementSetMessagingTimeout(rawElem, 0.03)

            let promoted = promoteLeafToInteractiveParent(rawElem)
            let role = copyStringAttr(promoted, kAXRoleAttribute as CFString) ?? "AXUnknown"
            let frame = copyFrame(promoted)

            if idx == 0 {
                bestElement = promoted
                bestRole = role
                bestFrame = frame
                if Self.snapEligibleRoles.contains(role) {
                    break
                }
            } else if Self.snapEligibleRoles.contains(role), let f = frame,
                      f.width > 2 && f.width <= maxSnapWidth && f.height > 2 && f.height <= maxSnapHeight {
                bestElement = promoted
                bestRole = role
                bestFrame = f
                break
            }
        }

        guard let targetElem = bestElement else {
            return nil
        }

        let subrole = copyStringAttr(targetElem, kAXSubroleAttribute as CFString)
        let title = resolveSemanticTitle(targetElem)

        var resolvedX = x
        var resolvedY = y
        var didSnap = false
        var logicalFrame: LogicalRect?

        if let f = bestFrame, f.width > 1, f.height > 1 {
            logicalFrame = LogicalRect(
                x: Double(f.origin.x),
                y: Double(f.origin.y),
                w: Double(f.size.width),
                h: Double(f.size.height)
            )
            let (sx, sy, snapped) = Self.computeSnapPoint(
                point: pt,
                frame: f,
                role: bestRole,
                maxW: maxSnapWidth,
                maxH: maxSnapHeight
            )
            resolvedX = sx
            resolvedY = sy
            didSnap = snapped
        }

        let us = (ProcessInfo.processInfo.systemUptime - t0) * 1_000_000.0
        let info = AXHitInfo(
            role: bestRole,
            subrole: subrole,
            title: title,
            frame: logicalFrame,
            snapped: didSnap,
            originalX: x,
            originalY: y,
            resolvedX: resolvedX,
            resolvedY: resolvedY,
            probeLatencyUs: (us * 10).rounded() / 10,
            axActionPerformed: nil
        )
        return AXProbeResolution(hit: info, element: targetElem, mockSupportsAXPress: false)
    }

    private func copyActionNames(_ elem: AXUIElement) -> [String] {
        var namesRef: CFArray?
        guard AXUIElementCopyActionNames(elem, &namesRef) == .success,
              let arr = namesRef as? [String] else {
            return []
        }
        return arr
    }

    private func promoteLeafToInteractiveParent(_ elem: AXUIElement) -> AXUIElement {
        var current = elem
        guard let role = copyStringAttr(current, kAXRoleAttribute as CFString),
              Self.leafDecoratorRoles.contains(role) else {
            return current
        }
        for _ in 0..<2 {
            var parentRef: CFTypeRef?
            guard AXUIElementCopyAttributeValue(current, kAXParentAttribute as CFString, &parentRef) == .success,
                  let p = parentRef,
                  CFGetTypeID(p) == AXUIElementGetTypeID() else {
                break
            }
            let parentElem = unsafeBitCast(p, to: AXUIElement.self)
            AXUIElementSetMessagingTimeout(parentElem, 0.03)
            if let pRole = copyStringAttr(parentElem, kAXRoleAttribute as CFString),
               Self.snapEligibleRoles.contains(pRole) {
                return parentElem
            }
            current = parentElem
        }
        return elem
    }

    private static func computeSnapPoint(
        point: CGPoint,
        frame: CGRect,
        role: String,
        maxW: CGFloat,
        maxH: CGFloat
    ) -> (Double, Double, Bool) {
        guard snapEligibleRoles.contains(role),
              frame.width >= 4, frame.height >= 4,
              frame.width <= maxW, frame.height <= maxH else {
            return (Double(point.x), Double(point.y), false)
        }

        if frame.width <= 140 && frame.height <= 56 && role != "AXTextField" && role != "AXSearchField" && role != "AXSlider" {
            let cx = Double(frame.midX.rounded())
            let cy = Double(frame.midY.rounded())
            let moved = hypot(cx - Double(point.x), cy - Double(point.y)) >= 0.5
            return (cx, cy, moved)
        }

        let insetX = min(6.0, frame.width * 0.25)
        let insetY = min(5.0, frame.height * 0.25)
        let safeRect = frame.insetBy(dx: insetX, dy: insetY)
        let clampedX = min(max(point.x, safeRect.minX), safeRect.maxX).rounded()
        let clampedY = min(max(point.y, safeRect.minY), safeRect.maxY).rounded()
        let moved = hypot(Double(clampedX - point.x), Double(clampedY - point.y)) >= 0.5
        return (Double(clampedX), Double(clampedY), moved)
    }

    private func resolveSemanticTitle(_ elem: AXUIElement) -> String? {
        for attr in [
            kAXTitleAttribute as CFString,
            kAXDescriptionAttribute as CFString,
            kAXPlaceholderValueAttribute as CFString,
            kAXHelpAttribute as CFString
        ] {
            if let s = copyStringAttr(elem, attr)?.trimmingCharacters(in: .whitespacesAndNewlines),
               !s.isEmpty {
                return s.count > 80 ? String(s.prefix(80)) : s
            }
        }
        return nil
    }

    private func copyStringAttr(_ elem: AXUIElement, _ attr: CFString) -> String? {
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
