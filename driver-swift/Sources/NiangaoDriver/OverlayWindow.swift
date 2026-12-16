import AppKit
import CoreGraphics
import Foundation

struct ActiveAnnotation {
    var spec: AnnotationSpec
    let expiresAt: Date
    var boundWindowID: UInt32?
    var anchorWinOrigin: CGPoint?
}

struct VirtualCursorRenderState {
    var visible: Bool = false
    var currentX: CGFloat = 300
    var currentY: CGFloat = 300
    var targetX: CGFloat = 300
    var targetY: CGFloat = 300
    var label: String = "Niangao AI"
    var colorHex: String = "#00E5FF"
    /// 0.0 -> 1.0 click ripple progress; >= 1.0 means no active pulse
    var pulseProgress: CGFloat = 1.0
    var expiresAt: Date = .distantPast
}

/// Full-screen transparent click-through overlay canvas.
/// Uses `sharingType = .none` so ScreenCaptureKit never captures the AI's own annotations or virtual cursor,
/// and `isFlipped = true` so top-left logical coordinates match CGEvent 1:1.
final class OverlayCanvasView: NSView {
    override var isFlipped: Bool { true }

    var hudText: String = "Niangao Ready"
    /// "idle" | "streaming" | "executing" | "preempted" | "confirm"
    var hudState: String = "idle"
    var annotations: [ActiveAnnotation] = []
    var virtualCursor = VirtualCursorRenderState()

    override func draw(_ dirtyRect: NSRect) {
        guard let ctx = NSGraphicsContext.current?.cgContext else { return }
        ctx.clear(bounds)

        // Only draw HUD pill when actively executing, confirming, or briefly notifying preemption — never clutter top-right when idle!
        if hudState != "idle" && !hudText.isEmpty {
            drawHUDPill(in: ctx)
        }

        let now = Date()
        for item in annotations where item.expiresAt > now {
            drawAnnotation(item.spec, in: ctx)
        }

        if virtualCursor.visible {
            drawVirtualCursor(virtualCursor, in: ctx)
        }
    }

    private func drawVirtualCursor(_ vc: VirtualCursorRenderState, in ctx: CGContext) {
        let accent = parseHexColor(vc.colorHex) ?? NSColor(calibratedRed: 0.0, green: 0.88, blue: 1.0, alpha: 0.98)
        let tip = CGPoint(x: vc.currentX, y: vc.currentY)

        ctx.saveGState()
        defer { ctx.restoreGState() }

        // 1. Expanding click pulse ring (when landing a click)
        if vc.pulseProgress < 1.0 {
            let p = max(0.0, min(1.0, vc.pulseProgress))
            let radius: CGFloat = 8.0 + 26.0 * p
            let alpha: CGFloat = (1.0 - p) * 0.85
            ctx.setStrokeColor(accent.withAlphaComponent(alpha).cgColor)
            ctx.setLineWidth(2.4)
            ctx.strokeEllipse(in: CGRect(x: tip.x - radius, y: tip.y - radius, width: radius * 2, height: radius * 2))
        }

        // 2. Vector AI pointer arrow (top-left tip at `tip`, distinct glowing style so user never confuses it with physical macOS pointer)
        let pointer = CGMutablePath()
        pointer.move(to: tip)
        pointer.addLine(to: CGPoint(x: tip.x, y: tip.y + 19.5))
        pointer.addLine(to: CGPoint(x: tip.x + 5.2, y: tip.y + 15.2))
        pointer.addLine(to: CGPoint(x: tip.x + 8.8, y: tip.y + 22.5))
        pointer.addLine(to: CGPoint(x: tip.x + 11.8, y: tip.y + 21.0))
        pointer.addLine(to: CGPoint(x: tip.x + 8.2, y: tip.y + 13.8))
        pointer.addLine(to: CGPoint(x: tip.x + 14.4, y: tip.y + 13.8))
        pointer.closeSubpath()

        ctx.setFillColor(accent.cgColor)
        ctx.addPath(pointer)
        ctx.fillPath()

        ctx.setStrokeColor(NSColor(calibratedWhite: 0.06, alpha: 0.95).cgColor)
        ctx.setLineWidth(1.5)
        ctx.addPath(pointer)
        ctx.strokePath()

        // 3. Attached AI cursor badge pill
        let badgeText = vc.label.isEmpty ? "AI" : vc.label
        drawTag(badgeText, at: CGPoint(x: tip.x + 16, y: tip.y + 14), color: accent, in: ctx)
    }

    private func drawHUDPill(in ctx: CGContext) {
        let dotColor: NSColor
        switch hudState {
        case "streaming":
            dotColor = NSColor(calibratedRed: 0.0, green: 0.88, blue: 0.55, alpha: 1.0)
        case "executing":
            dotColor = NSColor(calibratedRed: 0.0, green: 0.78, blue: 1.0, alpha: 1.0)
        case "preempted":
            dotColor = NSColor(calibratedRed: 1.0, green: 0.62, blue: 0.04, alpha: 1.0)
        case "confirm":
            dotColor = NSColor(calibratedRed: 1.0, green: 0.23, blue: 0.19, alpha: 1.0)
        default:
            dotColor = NSColor(calibratedWhite: 0.65, alpha: 1.0)
        }

        let attrs: [NSAttributedString.Key: Any] = [
            .font: NSFont.monospacedSystemFont(ofSize: 12.5, weight: .semibold),
            .foregroundColor: NSColor.white
        ]
        let attrStr = NSAttributedString(string: hudText, attributes: attrs)
        let textSize = attrStr.size()

        let padX: CGFloat = 14
        let padY: CGFloat = 7
        let dotSize: CGFloat = 8
        let gap: CGFloat = 8
        let pillW = padX * 2 + dotSize + gap + textSize.width
        let pillH = max(textSize.height + padY * 2, 28)
        let pillX = bounds.width - pillW - 20
        let pillY: CGFloat = 38 // Below macOS menu bar

        let pillRect = CGRect(x: pillX, y: pillY, width: pillW, height: pillH)
        let pillPath = CGPath(roundedRect: pillRect, cornerWidth: pillH / 2, cornerHeight: pillH / 2, transform: nil)

        ctx.saveGState()
        ctx.setFillColor(NSColor(calibratedWhite: 0.08, alpha: 0.84).cgColor)
        ctx.addPath(pillPath)
        ctx.fillPath()

        ctx.setStrokeColor(dotColor.withAlphaComponent(0.65).cgColor)
        ctx.setLineWidth(1.25)
        ctx.addPath(pillPath)
        ctx.strokePath()

        let dotRect = CGRect(
            x: pillX + padX,
            y: pillY + (pillH - dotSize) / 2,
            width: dotSize,
            height: dotSize
        )
        ctx.setFillColor(dotColor.cgColor)
        ctx.fillEllipse(in: dotRect)
        ctx.restoreGState()

        attrStr.draw(at: CGPoint(
            x: pillX + padX + dotSize + gap,
            y: pillY + (pillH - textSize.height) / 2
        ))
    }

    private func drawAnnotation(_ spec: AnnotationSpec, in ctx: CGContext) {
        let strokeColor = parseHexColor(spec.color) ?? NSColor(calibratedRed: 0.0, green: 0.85, blue: 1.0, alpha: 0.95)
        ctx.saveGState()
        defer { ctx.restoreGState() }

        switch spec.kind {
        case "box":
            let w = CGFloat(spec.w ?? 120)
            let h = CGFloat(spec.h ?? 44)
            let rect = CGRect(x: CGFloat(spec.x), y: CGFloat(spec.y), width: w, height: h)
            let path = CGPath(roundedRect: rect, cornerWidth: 8, cornerHeight: 8, transform: nil)

            ctx.setFillColor(strokeColor.withAlphaComponent(0.10).cgColor)
            ctx.addPath(path)
            ctx.fillPath()

            ctx.setStrokeColor(strokeColor.cgColor)
            ctx.setLineWidth(2.5)
            ctx.addPath(path)
            ctx.strokePath()

            if let label = spec.label, !label.isEmpty {
                drawTag(label, at: CGPoint(x: rect.minX, y: max(4, rect.minY - 24)), color: strokeColor, in: ctx)
            }

        case "arrow":
            let start = CGPoint(x: CGFloat(spec.x), y: CGFloat(spec.y))
            let end = CGPoint(x: CGFloat(spec.toX ?? spec.x + 60), y: CGFloat(spec.toY ?? spec.y + 60))
            ctx.setStrokeColor(strokeColor.cgColor)
            ctx.setLineWidth(3.0)
            ctx.setLineCap(.round)
            ctx.move(to: start)
            ctx.addLine(to: end)
            ctx.strokePath()

            let angle = atan2(end.y - start.y, end.x - start.x)
            let headLen: CGFloat = 13.0
            let wing1 = CGPoint(
                x: end.x - headLen * cos(angle - .pi / 6),
                y: end.y - headLen * sin(angle - .pi / 6)
            )
            let wing2 = CGPoint(
                x: end.x - headLen * cos(angle + .pi / 6),
                y: end.y - headLen * sin(angle + .pi / 6)
            )
            ctx.move(to: end)
            ctx.addLine(to: wing1)
            ctx.move(to: end)
            ctx.addLine(to: wing2)
            ctx.strokePath()

            if let label = spec.label, !label.isEmpty {
                drawTag(label, at: CGPoint(x: start.x + 8, y: max(4, start.y - 24)), color: strokeColor, in: ctx)
            }

        default: // "point" reticle
            let center = CGPoint(x: CGFloat(spec.x), y: CGFloat(spec.y))
            let outerR: CGFloat = 18
            let innerR: CGFloat = 5

            ctx.setFillColor(strokeColor.withAlphaComponent(0.18).cgColor)
            ctx.fillEllipse(in: CGRect(x: center.x - outerR, y: center.y - outerR, width: outerR * 2, height: outerR * 2))

            ctx.setStrokeColor(strokeColor.cgColor)
            ctx.setLineWidth(2.2)
            ctx.strokeEllipse(in: CGRect(x: center.x - outerR, y: center.y - outerR, width: outerR * 2, height: outerR * 2))

            ctx.setFillColor(strokeColor.cgColor)
            ctx.fillEllipse(in: CGRect(x: center.x - innerR, y: center.y - innerR, width: innerR * 2, height: innerR * 2))

            if let label = spec.label, !label.isEmpty {
                drawTag(label, at: CGPoint(x: center.x + outerR + 6, y: center.y - 11), color: strokeColor, in: ctx)
            }
        }
    }

    private func drawTag(_ text: String, at origin: CGPoint, color: NSColor, in ctx: CGContext) {
        let attrs: [NSAttributedString.Key: Any] = [
            .font: NSFont.systemFont(ofSize: 12, weight: .semibold),
            .foregroundColor: NSColor.white
        ]
        let attrStr = NSAttributedString(string: text, attributes: attrs)
        let sz = attrStr.size()
        let rect = CGRect(x: origin.x, y: origin.y, width: sz.width + 14, height: sz.height + 6)
        let path = CGPath(roundedRect: rect, cornerWidth: 6, cornerHeight: 6, transform: nil)

        ctx.setFillColor(NSColor(calibratedWhite: 0.08, alpha: 0.88).cgColor)
        ctx.addPath(path)
        ctx.fillPath()

        ctx.setStrokeColor(color.cgColor)
        ctx.setLineWidth(1.2)
        ctx.addPath(path)
        ctx.strokePath()

        attrStr.draw(at: CGPoint(x: origin.x + 7, y: origin.y + 3))
    }

    private func parseHexColor(_ hex: String?) -> NSColor? {
        guard var s = hex?.trimmingCharacters(in: .whitespacesAndNewlines), !s.isEmpty else {
            return nil
        }
        if s.hasPrefix("#") { s.removeFirst() }
        guard s.count == 6, let val = UInt64(s, radix: 16) else { return nil }
        let r = CGFloat((val >> 16) & 0xFF) / 255.0
        let g = CGFloat((val >> 8) & 0xFF) / 255.0
        let b = CGFloat(val & 0xFF) / 255.0
        return NSColor(calibratedRed: r, green: g, blue: b, alpha: 0.95)
    }
}

final class OverlayController {
    private var window: NSWindow?
    private let canvasView = OverlayCanvasView()
    private var pruneTimer: Timer?
    private var animTimer: Timer?
    private let headless: Bool

    private let stateLock = NSLock()
    private var trackedAnnotations: [ActiveAnnotation] = []
    private var latestCursorSpec = VirtualCursorSpec(
        x: 300,
        y: 300,
        label: "Niangao AI",
        color: "#00E5FF",
        visible: false,
        pulse: false
    )

    init(headless: Bool = false) {
        self.headless = headless
    }

    func setupOnMainThread() {
        guard !headless, let screen = NSScreen.main else { return }
        let frame = screen.frame
        let win = NSWindow(
            contentRect: frame,
            styleMask: [.borderless],
            backing: .buffered,
            defer: false
        )
        win.isOpaque = false
        win.backgroundColor = .clear
        win.hasShadow = false
        win.ignoresMouseEvents = true
        win.level = .screenSaver
        // Prevent ScreenCaptureKit from seeing our own overlay boxes, HUD & virtual AI cursor
        win.sharingType = .none
        win.collectionBehavior = [.canJoinAllSpaces, .fullScreenAuxiliary, .stationary, .ignoresCycle]

        canvasView.frame = CGRect(origin: .zero, size: frame.size)
        win.contentView = canvasView
        win.orderFrontRegardless()
        self.window = win

        pruneTimer = Timer.scheduledTimer(withTimeInterval: 1.0 / 15.0, repeats: true) { [weak self] _ in
            self?.pruneAndTrackWindows()
        }
    }

    func updateHUD(text: String, state: String) {
        DispatchQueue.main.async {
            self.canvasView.hudText = text
            self.canvasView.hudState = state
            self.canvasView.needsDisplay = true
        }
    }

    /// Smoothly glides or pulses the independent Overlay Virtual AI Cursor without moving the physical HID mouse.
    func updateVirtualCursor(_ spec: VirtualCursorSpec) {
        let visible = spec.visible ?? true
        let pulse = spec.pulse ?? false
        let label = spec.label ?? latestCursorSnapshot().label ?? "Niangao AI"
        let color = spec.color ?? latestCursorSnapshot().color ?? "#00E5FF"

        stateLock.lock()
        latestCursorSpec = VirtualCursorSpec(
            x: spec.x,
            y: spec.y,
            label: label,
            color: color,
            visible: visible,
            pulse: pulse
        )
        stateLock.unlock()

        guard !headless else { return }
        DispatchQueue.main.async {
            let wasHidden = !self.canvasView.virtualCursor.visible
            self.canvasView.virtualCursor.visible = visible
            self.canvasView.virtualCursor.expiresAt = Date().addingTimeInterval(2.0)
            self.canvasView.virtualCursor.targetX = CGFloat(spec.x)
            self.canvasView.virtualCursor.targetY = CGFloat(spec.y)
            self.canvasView.virtualCursor.label = label
            self.canvasView.virtualCursor.colorHex = color
            if wasHidden && visible {
                // First appearance snaps directly to start position instead of flying from (0,0)
                self.canvasView.virtualCursor.currentX = CGFloat(spec.x)
                self.canvasView.virtualCursor.currentY = CGFloat(spec.y)
            }
            if pulse {
                self.canvasView.virtualCursor.pulseProgress = 0.0
            }
            self.canvasView.needsDisplay = true
            self.ensureAnimationLoopOnMain()
        }
    }

    func hideVirtualCursor() {
        let snap = latestCursorSnapshot()
        updateVirtualCursor(VirtualCursorSpec(
            x: snap.x,
            y: snap.y,
            label: snap.label,
            color: snap.color,
            visible: false,
            pulse: false
        ))
    }

    func latestCursorSnapshot() -> VirtualCursorSpec {
        stateLock.lock()
        defer { stateLock.unlock() }
        return latestCursorSpec
    }

    private func ensureAnimationLoopOnMain() {
        guard animTimer == nil else { return }
        animTimer = Timer.scheduledTimer(withTimeInterval: 1.0 / 60.0, repeats: true) { [weak self] timer in
            guard let self = self else {
                timer.invalidate()
                return
            }
            var vc = self.canvasView.virtualCursor
            if !vc.visible {
                timer.invalidate()
                self.animTimer = nil
                self.canvasView.needsDisplay = true
                return
            }

            let dx = vc.targetX - vc.currentX
            let dy = vc.targetY - vc.currentY
            let dist = hypot(dx, dy)
            var active = false

            if dist > 0.5 {
                // Exponential ease-out smoothing (fast initial glide, crisp settle)
                vc.currentX += dx * 0.34
                vc.currentY += dy * 0.34
                active = true
            } else {
                vc.currentX = vc.targetX
                vc.currentY = vc.targetY
            }

            if vc.pulseProgress < 1.0 {
                vc.pulseProgress = min(1.0, vc.pulseProgress + 0.07)
                active = true
            }

            self.canvasView.virtualCursor = vc
            self.canvasView.needsDisplay = true

            if !active {
                timer.invalidate()
                self.animTimer = nil
            }
        }
    }

    func setAnnotations(_ specs: [AnnotationSpec]) {
        let now = Date()
        let winMap = headless ? [:] : Self.queryVisibleWindowOrigins()

        let mapped = specs.map { spec -> ActiveAnnotation in
            let ttlSec = Double(spec.ttlMs ?? 2500) / 1000.0
            var boundID = spec.windowId
            var anchorOrigin: CGPoint?

            if let explicitID = boundID {
                anchorOrigin = winMap[explicitID]?.origin ?? .zero
            } else if !headless {
                // Auto-bind InkTracking to the topmost normal app window containing (spec.x, spec.y)
                let pt = CGPoint(x: spec.x, y: spec.y)
                if let hit = Self.findTopmostWindow(containing: pt) {
                    boundID = hit.id
                    anchorOrigin = hit.bounds.origin
                }
            }

            var tagged = spec
            tagged.windowId = boundID
            return ActiveAnnotation(
                spec: tagged,
                expiresAt: now.addingTimeInterval(ttlSec),
                boundWindowID: boundID,
                anchorWinOrigin: anchorOrigin
            )
        }

        stateLock.lock()
        var existing = trackedAnnotations.filter { item in
            item.expiresAt > now && !specs.contains(where: { $0.id == item.spec.id })
        }
        existing.append(contentsOf: mapped)
        trackedAnnotations = existing
        let snapshotForCanvas = existing
        stateLock.unlock()

        guard !headless else { return }
        DispatchQueue.main.async {
            self.canvasView.annotations = snapshotForCanvas
            self.canvasView.needsDisplay = true
        }
    }

    func clearAnnotations() {
        stateLock.lock()
        trackedAnnotations.removeAll()
        stateLock.unlock()

        guard !headless else { return }
        DispatchQueue.main.async {
            self.canvasView.annotations.removeAll()
            self.canvasView.needsDisplay = true
        }
    }

    func activeAnnotationsSnapshot() -> [AnnotationSpec] {
        let now = Date()
        stateLock.lock()
        defer { stateLock.unlock() }
        return trackedAnnotations.filter { $0.expiresAt > now }.map { $0.spec }
    }

    /// Deterministic InkTracking delta shift (used by both live WindowServer tracking and automated E2E tests).
    func applyWindowTranslation(windowId: UInt32, dx: Double, dy: Double) {
        guard abs(dx) > 0.01 || abs(dy) > 0.01 else { return }
        stateLock.lock()
        var changed = false
        for i in trackedAnnotations.indices {
            if trackedAnnotations[i].boundWindowID == windowId {
                trackedAnnotations[i].spec.x += dx
                trackedAnnotations[i].spec.y += dy
                if let tx = trackedAnnotations[i].spec.toX {
                    trackedAnnotations[i].spec.toX = tx + dx
                }
                if let ty = trackedAnnotations[i].spec.toY {
                    trackedAnnotations[i].spec.toY = ty + dy
                }
                if let orig = trackedAnnotations[i].anchorWinOrigin {
                    trackedAnnotations[i].anchorWinOrigin = CGPoint(x: orig.x + dx, y: orig.y + dy)
                }
                changed = true
            }
        }
        let snap = trackedAnnotations
        stateLock.unlock()

        if changed && !headless {
            DispatchQueue.main.async {
                self.canvasView.annotations = snap
                self.canvasView.needsDisplay = true
            }
        }
    }

    private func pruneAndTrackWindows() {
        let now = Date()
        if canvasView.virtualCursor.visible && canvasView.virtualCursor.expiresAt <= now {
            canvasView.virtualCursor.visible = false
            canvasView.needsDisplay = true
        }
        stateLock.lock()
        let beforeCount = trackedAnnotations.count
        if beforeCount == 0 {
            stateLock.unlock()
            return
        }
        trackedAnnotations.removeAll { $0.expiresAt <= now }
        let hasWindowBound = trackedAnnotations.contains { $0.boundWindowID != nil }
        stateLock.unlock()

        var mutated = false
        if hasWindowBound && !headless {
            let winMap = Self.queryVisibleWindowOrigins()
            stateLock.lock()
            for i in trackedAnnotations.indices {
                guard let wid = trackedAnnotations[i].boundWindowID,
                      let prevOrigin = trackedAnnotations[i].anchorWinOrigin,
                      let curBounds = winMap[wid] else {
                    continue
                }
                let dx = Double(curBounds.origin.x - prevOrigin.x)
                let dy = Double(curBounds.origin.y - prevOrigin.y)
                if abs(dx) >= 0.5 || abs(dy) >= 0.5 {
                    trackedAnnotations[i].spec.x += dx
                    trackedAnnotations[i].spec.y += dy
                    if let tx = trackedAnnotations[i].spec.toX {
                        trackedAnnotations[i].spec.toX = tx + dx
                    }
                    if let ty = trackedAnnotations[i].spec.toY {
                        trackedAnnotations[i].spec.toY = ty + dy
                    }
                    trackedAnnotations[i].anchorWinOrigin = curBounds.origin
                    mutated = true
                }
            }
            stateLock.unlock()
        }

        stateLock.lock()
        let afterCount = trackedAnnotations.count
        let snap = trackedAnnotations
        stateLock.unlock()

        if mutated || afterCount != beforeCount {
            canvasView.annotations = snap
            canvasView.needsDisplay = true
        }
    }

    private static func findTopmostWindow(containing pt: CGPoint) -> (id: UInt32, bounds: CGRect)? {
        let myPID = ProcessInfo.processInfo.processIdentifier
        guard let infoList = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements], kCGNullWindowID) as? [[String: Any]] else {
            return nil
        }
        for entry in infoList {
            guard let layer = entry[kCGWindowLayer as String] as? Int, layer == 0,
                  let ownerPID = entry[kCGWindowOwnerPID as String] as? Int32, ownerPID != myPID,
                  let wid = entry[kCGWindowNumber as String] as? UInt32,
                  let boundsDict = entry[kCGWindowBounds as String] as? NSDictionary,
                  let rect = CGRect(dictionaryRepresentation: boundsDict),
                  rect.contains(pt) else {
                continue
            }
            return (wid, rect)
        }
        return nil
    }

    private static func queryVisibleWindowOrigins() -> [UInt32: CGRect] {
        let myPID = ProcessInfo.processInfo.processIdentifier
        guard let infoList = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements], kCGNullWindowID) as? [[String: Any]] else {
            return [:]
        }
        var out: [UInt32: CGRect] = [:]
        for entry in infoList {
            guard let layer = entry[kCGWindowLayer as String] as? Int, layer == 0,
                  let ownerPID = entry[kCGWindowOwnerPID as String] as? Int32, ownerPID != myPID,
                  let wid = entry[kCGWindowNumber as String] as? UInt32,
                  let boundsDict = entry[kCGWindowBounds as String] as? NSDictionary,
                  let rect = CGRect(dictionaryRepresentation: boundsDict) else {
                continue
            }
            out[wid] = rect
        }
        return out
    }
}
