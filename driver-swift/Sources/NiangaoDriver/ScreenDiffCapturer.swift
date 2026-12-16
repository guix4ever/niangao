import AppKit
import CoreGraphics
import CoreMedia
import CoreVideo
import Foundation
import ImageIO
import ScreenCaptureKit
import UniformTypeIdentifiers

/// Performs 16x16 spatial tile patch-differencing on BGRA pixel buffers so static desktop screens
/// do not trigger redundant JPEG encoding or burn multimodal VLM prefill tokens.
struct PatchDiffAnalyzer {
    let gridCols: Int = 16
    let gridRows: Int = 16
    let tileChannelNoiseFloor: Int = 10

    private var previousSignature: [UInt8]?
    private var previousWidth: Int = 0
    private var previousHeight: Int = 0

    mutating func reset() {
        previousSignature = nil
    }

    mutating func analyze(pixelBuffer: CVPixelBuffer) -> (changedRatio: Double, dirtyRects: [DirtyRect]) {
        CVPixelBufferLockBaseAddress(pixelBuffer, .readOnly)
        defer { CVPixelBufferUnlockBaseAddress(pixelBuffer, .readOnly) }

        let width = CVPixelBufferGetWidth(pixelBuffer)
        let height = CVPixelBufferGetHeight(pixelBuffer)
        let bytesPerRow = CVPixelBufferGetBytesPerRow(pixelBuffer)
        guard width >= gridCols && height >= gridRows,
              let basePtr = CVPixelBufferGetBaseAddress(pixelBuffer)?.assumingMemoryBound(to: UInt8.self) else {
            return (1.0, [DirtyRect(x: 0, y: 0, w: width, h: height)])
        }

        let samplesPerTileSide = 8
        let samplesPerTile = samplesPerTileSide * samplesPerTileSide
        let totalTiles = gridCols * gridRows
        var currentSig = [UInt8](repeating: 0, count: totalTiles * samplesPerTile)

        let tileW = width / gridCols
        let tileH = height / gridRows

        for ty in 0..<gridRows {
            for tx in 0..<gridCols {
                let tileIdx = ty * gridCols + tx
                let baseOffset = tileIdx * samplesPerTile
                for sy in 0..<samplesPerTileSide {
                    let py = min(height - 1, ty * tileH + (sy * tileH) / samplesPerTileSide)
                    let rowPtr = basePtr.advanced(by: py * bytesPerRow)
                    for sx in 0..<samplesPerTileSide {
                        let px = min(width - 1, tx * tileW + (sx * tileW) / samplesPerTileSide)
                        let p = rowPtr.advanced(by: px * 4)
                        let luma = (Int(p[0]) + (Int(p[1]) << 1) + Int(p[2])) >> 2
                        currentSig[baseOffset + sy * samplesPerTileSide + sx] = UInt8(clamping: luma)
                    }
                }
            }
        }

        guard let prev = previousSignature, previousWidth == width, previousHeight == height else {
            previousSignature = currentSig
            previousWidth = width
            previousHeight = height
            return (1.0, [DirtyRect(x: 0, y: 0, w: width, h: height)])
        }

        var dirtyCount = 0
        var dirtyRects: [DirtyRect] = []

        for ty in 0..<gridRows {
            for tx in 0..<gridCols {
                let tileIdx = ty * gridCols + tx
                let baseOffset = tileIdx * samplesPerTile
                var diffSum = 0
                for i in 0..<samplesPerTile {
                    diffSum += abs(Int(currentSig[baseOffset + i]) - Int(prev[baseOffset + i]))
                }
                let meanDiff = diffSum / samplesPerTile
                if meanDiff >= tileChannelNoiseFloor {
                    dirtyCount += 1
                    dirtyRects.append(DirtyRect(
                        x: tx * tileW,
                        y: ty * tileH,
                        w: tileW,
                        h: tileH
                    ))
                }
            }
        }

        let ratio = Double(dirtyCount) / Double(totalTiles)
        if dirtyCount > 0 {
            previousSignature = currentSig
        }
        return (ratio, dirtyRects)
    }
}

final class ScreenDiffCapturer: NSObject, SCStreamOutput, SCStreamDelegate {
    private let captureQueue = DispatchQueue(label: "com.guix4ever.niangao.driver.screencapture", qos: .userInteractive)
    private let ciContext = CIContext(options: [.useSoftwareRenderer: false])
    private var stream: SCStream?
    private var diffAnalyzer = PatchDiffAnalyzer()

    private let bufferLock = NSLock()
    /// Retains the freshest full-resolution Retina `CVPixelBuffer` for on-demand 1:1 ROI close-up cropping (`crop_roi`).
    private var latestRawPixelBuffer: CVPixelBuffer?

    private var fps: Int = 4
    private var diffThreshold: Double = 0.012
    private var jpegQuality: Double = 0.68
    /// Overview stream downscale cap (keeps full-screen video streaming lightweight), while `latestRawPixelBuffer` preserves native Retina detail!
    private var maxDimension: Int = 1440
    private var heartbeatSec: TimeInterval = 3.0
    var drawCalibrationGrid: Bool = false
    var privacyApp: String?
    var privacyWindowId: UInt32?
    var logicalScreenSizeProvider: (() -> CGSize)?
    var virtualCursorNorm1000Provider: (() -> CGPoint?)?

    private var seq: UInt64 = 0
    private var lastEmittedTime: TimeInterval = 0
    private let syntheticMode: Bool
    private var syntheticTimer: DispatchSourceTimer?

    private let onFrame: (DriverEvent) -> Void
    private let onError: (String) -> Void

    init(syntheticMode: Bool = false, onFrame: @escaping (DriverEvent) -> Void, onError: @escaping (String) -> Void) {
        self.syntheticMode = syntheticMode
        self.onFrame = onFrame
        self.onError = onError
        super.init()
    }

    func forceNextKeyframe() {
        captureQueue.async {
            self.diffAnalyzer.reset()
            self.lastEmittedTime = 0
        }
    }

    func updateConfig(_ cfg: DriverConfigSpec) {
        if cfg.clearPrivacy == true {
            self.privacyApp = nil
            self.privacyWindowId = nil
        } else {
            if let pa = cfg.privacyApp {
                self.privacyApp = pa.isEmpty ? nil : pa
            }
            if let pw = cfg.privacyWindowId {
                self.privacyWindowId = (pw == 0) ? nil : pw
            }
        }
        captureQueue.async {
            let oldFps = self.fps
            if let v = cfg.fps, v >= 1 && v <= 30 { self.fps = v }
            if let v = cfg.diffThreshold, v >= 0.0 && v <= 1.0 { self.diffThreshold = v }
            if let v = cfg.jpegQuality, v >= 0.1 && v <= 1.0 { self.jpegQuality = v }
            if let v = cfg.maxDimension, v >= 480 && v <= 3840 { self.maxDimension = v }
            if let v = cfg.heartbeatMs, v >= 250 { self.heartbeatSec = Double(v) / 1000.0 }
            if let dg = cfg.drawGrid { self.drawCalibrationGrid = dg }
            self.diffAnalyzer.reset()

            if !self.syntheticMode, oldFps != self.fps, self.stream != nil {
                Task { await self.restartRealStream() }
            }
        }
    }

    func start() {
        if syntheticMode {
            startSyntheticFrames()
            return
        }
        guard CGPreflightScreenCaptureAccess() else {
            onError("macOS Screen Recording permission not granted (System Settings -> Privacy & Security -> Screen Recording)")
            return
        }
        Task {
            await startRealStream()
        }
    }

    func stop() {
        syntheticTimer?.cancel()
        syntheticTimer = nil
        if let s = stream {
            Task {
                try? await s.stopCapture()
            }
            stream = nil
        }
    }

    /// Crops a crisp native-resolution Retina patch around `(req.x, req.y)` (top-left logical screen points)
    /// without downscaling, so small fonts, line numbers, and dense tables remain 100% legible.
    func cropHighResROI(req: ROICropRequest, logicalScreenSize: CGSize) -> ROICropResult? {
        bufferLock.lock()
        var pb = latestRawPixelBuffer
        bufferLock.unlock()

        if pb == nil && syntheticMode {
            pb = Self.makeSyntheticBuffer(width: 1280, height: 800, phase: 1)
        }
        guard let pixelBuffer = pb else {
            return nil
        }

        let bufW = Double(CVPixelBufferGetWidth(pixelBuffer))
        let bufH = Double(CVPixelBufferGetHeight(pixelBuffer))
        let screenW = max(1.0, Double(logicalScreenSize.width))
        let screenH = max(1.0, Double(logicalScreenSize.height))

        let reqW = max(64.0, min(screenW, req.w ?? 360.0))
        let reqH = max(64.0, min(screenH, req.h ?? 240.0))

        // Center crop around (req.x, req.y) when w/h represent the inspection window size, clamped to screen bounds
        let leftPt = max(0.0, min(screenW - reqW, req.x - reqW / 2.0))
        let topPt = max(0.0, min(screenH - reqH, req.y - reqH / 2.0))

        let scaleX = bufW / screenW
        let scaleY = bufH / screenH

        let pxX = (leftPt * scaleX).rounded(.down)
        let pxW = max(32.0, min(bufW - pxX, (reqW * scaleX).rounded()))
        let pxH = max(32.0, min(bufH, (reqH * scaleY).rounded()))
        // CIImage uses bottom-left origin whereas macOS CGEvent / logical coords use top-left origin!
        let ciBottomY = max(0.0, bufH - (topPt * scaleY) - pxH)

        let cropCIRect = CGRect(x: pxX, y: ciBottomY, width: pxW, height: pxH)
        let ciImg = CIImage(cvPixelBuffer: pixelBuffer).cropped(to: cropCIRect)
        guard var cgImg = ciContext.createCGImage(ciImg, from: ciImg.extent) else {
            return nil
        }
        if let allowed = WindowScannerAndPrivacy.matchingAllowedRects(
            privacyApp: privacyApp,
            privacyWindowId: privacyWindowId,
            syntheticMode: syntheticMode,
            logicalScreenSize: logicalScreenSize
        ) {
            let shiftedAllowed = allowed.map { r in
                CGRect(x: r.origin.x - leftPt, y: r.origin.y - topPt, width: r.size.width, height: r.size.height)
            }
            if let masked = WindowScannerAndPrivacy.applyPrivacyMask(
                to: cgImg,
                logicalScreenSize: CGSize(width: reqW, height: reqH),
                allowedLogicalRects: shiftedAllowed
            ) {
                cgImg = masked
            }
        }
        guard let jpegData = Self.encodeCGImageToJPEG(cgImage: cgImg, quality: 0.88) else {
            return nil
        }

        return ROICropResult(
            logicalRect: LogicalRect(
                x: leftPt.rounded(),
                y: topPt.rounded(),
                w: reqW.rounded(),
                h: reqH.rounded()
            ),
            pixelWidth: cgImg.width,
            pixelHeight: cgImg.height,
            jpegBase64: jpegData.base64EncodedString()
        )
    }

    private func restartRealStream() async {
        if let s = stream {
            try? await s.stopCapture()
            stream = nil
        }
        await startRealStream()
    }

    private func startRealStream() async {
        do {
            let content = try await SCShareableContent.excludingDesktopWindows(false, onScreenWindowsOnly: true)
            guard let display = content.displays.first else {
                onError("no active display found via ScreenCaptureKit")
                return
            }

            let backingScale = NSScreen.main?.backingScaleFactor ?? 2.0
            let filter = SCContentFilter(display: display, excludingWindows: [])
            let cfg = SCStreamConfiguration()

            // Capture at native Retina pixel resolution (capped at 3456px long edge) so `crop_roi` gets crystal-clear native pixels!
            let nativeW = Double(display.width) * Double(backingScale)
            let nativeH = Double(display.height) * Double(backingScale)
            let maxNativeCap = 3456.0
            let capScale = max(nativeW, nativeH) > maxNativeCap ? (maxNativeCap / max(nativeW, nativeH)) : 1.0
            cfg.width = max(640, Int(nativeW * capScale) & ~1)
            cfg.height = max(400, Int(nativeH * capScale) & ~1)
            cfg.pixelFormat = kCVPixelFormatType_32BGRA
            cfg.showsCursor = true
            cfg.queueDepth = 3
            cfg.minimumFrameInterval = CMTime(value: 1, timescale: CMTimeScale(max(1, fps)))

            let newStream = SCStream(filter: filter, configuration: cfg, delegate: self)
            try newStream.addStreamOutput(self, type: .screen, sampleHandlerQueue: captureQueue)
            try await newStream.startCapture()
            self.stream = newStream
        } catch {
            onError("ScreenCaptureKit start failed: \(error.localizedDescription)")
        }
    }

    func stream(_ stream: SCStream, didStopWithError error: Error) {
        onError("ScreenCaptureKit stream stopped: \(error.localizedDescription)")
    }

    func stream(_ stream: SCStream, didOutputSampleBuffer sampleBuffer: CMSampleBuffer, of outputType: SCStreamOutputType) {
        guard outputType == .screen,
              CMSampleBufferIsValid(sampleBuffer),
              let pixelBuffer = CMSampleBufferGetImageBuffer(sampleBuffer) else {
            return
        }
        processPixelBuffer(pixelBuffer)
    }

    private func processPixelBuffer(_ pixelBuffer: CVPixelBuffer) {
        bufferLock.lock()
        latestRawPixelBuffer = pixelBuffer
        bufferLock.unlock()

        let now = ProcessInfo.processInfo.systemUptime
        let (changedRatio, rawDirtyRects) = diffAnalyzer.analyze(pixelBuffer: pixelBuffer)
        let heartbeatDue = (now - lastEmittedTime) >= heartbeatSec

        guard changedRatio >= diffThreshold || heartbeatDue || seq == 0 else {
            return
        }

        let rawW = CVPixelBufferGetWidth(pixelBuffer)
        let rawH = CVPixelBufferGetHeight(pixelBuffer)
        let maxSide = max(rawW, rawH)
        let outScale = maxSide > maxDimension ? (Double(maxDimension) / Double(maxSide)) : 1.0

        guard let (jpegData, outW, outH) = encodeScaledOverviewJPEG(pixelBuffer: pixelBuffer, scale: outScale, quality: jpegQuality) else {
            return
        }

        seq &+= 1
        lastEmittedTime = now

        // Scale dirtyRects to match overview frame pixel coordinates
        let scaledDirty: [DirtyRect] = rawDirtyRects.prefix(32).map { r in
            DirtyRect(
                x: Int((Double(r.x) * outScale).rounded()),
                y: Int((Double(r.y) * outScale).rounded()),
                w: max(1, Int((Double(r.w) * outScale).rounded())),
                h: max(1, Int((Double(r.h) * outScale).rounded()))
            )
        }

        var ev = DriverEvent(type: "frame")
        ev.seq = seq
        ev.frameWidth = outW
        ev.frameHeight = outH
        ev.changedRatio = (changedRatio * 10000).rounded() / 10000
        ev.dirtyRects = scaledDirty
        ev.jpegBase64 = jpegData.base64EncodedString()
        onFrame(ev)
    }

    private func encodeScaledOverviewJPEG(pixelBuffer: CVPixelBuffer, scale: Double, quality: Double) -> (Data, Int, Int)? {
        var ciImage = CIImage(cvPixelBuffer: pixelBuffer)
        if scale < 0.999 {
            ciImage = ciImage.transformed(by: CGAffineTransform(scaleX: scale, y: scale))
        }
        guard var cgImage = ciContext.createCGImage(ciImage, from: ciImage.extent) else {
            return nil
        }
        let logicalSz = logicalScreenSizeProvider?() ?? CGSize(width: 1440, height: 900)
        if let allowed = WindowScannerAndPrivacy.matchingAllowedRects(
            privacyApp: privacyApp,
            privacyWindowId: privacyWindowId,
            syntheticMode: syntheticMode,
            logicalScreenSize: logicalSz
        ), let masked = WindowScannerAndPrivacy.applyPrivacyMask(
            to: cgImage,
            logicalScreenSize: logicalSz,
            allowedLogicalRects: allowed
        ) {
            cgImage = masked
        }
        if drawCalibrationGrid {
            let curNorm = virtualCursorNorm1000Provider?()
            if let calibrated = CalibrationGridRenderer.renderCalibratedJPEG(
                from: cgImage,
                logicalWidth: 1000,
                logicalHeight: 1000,
                cursorPoint: curNorm,
                majorStep: 100,
                minorStep: 50,
                quality: max(0.75, quality)
            ) {
                return (calibrated, cgImage.width, cgImage.height)
            }
        }
        guard let data = Self.encodeCGImageToJPEG(cgImage: cgImage, quality: quality) else {
            return nil
        }
        return (data, cgImage.width, cgImage.height)
    }

    func snapshotLatestCGImage() -> CGImage? {
        bufferLock.lock()
        var pb = latestRawPixelBuffer
        bufferLock.unlock()
        if pb == nil && syntheticMode {
            pb = Self.makeSyntheticBuffer(width: 1280, height: 800, phase: 1)
        }
        guard let pixelBuffer = pb else { return nil }
        let ci = CIImage(cvPixelBuffer: pixelBuffer)
        guard var cgImg = ciContext.createCGImage(ci, from: ci.extent) else { return nil }
        let logicalSz = logicalScreenSizeProvider?() ?? CGSize(width: 1440, height: 900)
        if let allowed = WindowScannerAndPrivacy.matchingAllowedRects(
            privacyApp: privacyApp,
            privacyWindowId: privacyWindowId,
            syntheticMode: syntheticMode,
            logicalScreenSize: logicalSz
        ), let masked = WindowScannerAndPrivacy.applyPrivacyMask(
            to: cgImg,
            logicalScreenSize: logicalSz,
            allowedLogicalRects: allowed
        ) {
            cgImg = masked
        }
        return cgImg
    }

    private func startSyntheticFrames() {
        let timer = DispatchSource.makeTimerSource(queue: captureQueue)
        let intervalMs = max(50, 1000 / max(1, fps))
        timer.schedule(deadline: .now() + .milliseconds(40), repeating: .milliseconds(intervalMs))
        var tick = 0
        timer.setEventHandler { [weak self] in
            guard let self = self else { return }
            tick += 1
            let visualPhase = (tick == 1) ? 1 : (tick / 4)
            // High-res 1280x800 synthetic Retina buffer to test both downscaled overview AND 2x high-res ROI cropping!
            if let pb = Self.makeSyntheticBuffer(width: 1280, height: 800, phase: visualPhase) {
                self.processPixelBuffer(pb)
            }
        }
        self.syntheticTimer = timer
        timer.resume()
    }

    private static func makeSyntheticBuffer(width: Int, height: Int, phase: Int) -> CVPixelBuffer? {
        var pb: CVPixelBuffer?
        let attrs: [CFString: Any] = [
            kCVPixelBufferCGImageCompatibilityKey: true,
            kCVPixelBufferCGBitmapContextCompatibilityKey: true
        ]
        guard CVPixelBufferCreate(kCFAllocatorDefault, width, height, kCVPixelFormatType_32BGRA, attrs as CFDictionary, &pb) == kCVReturnSuccess,
              let buffer = pb else {
            return nil
        }
        CVPixelBufferLockBaseAddress(buffer, [])
        defer { CVPixelBufferUnlockBaseAddress(buffer, []) }
        guard let base = CVPixelBufferGetBaseAddress(buffer)?.assumingMemoryBound(to: UInt8.self) else {
            return nil
        }
        let bpr = CVPixelBufferGetBytesPerRow(buffer)
        for y in 0..<height {
            let row = base.advanced(by: y * bpr)
            for x in 0..<width {
                let p = row.advanced(by: x * 4)
                p[0] = 36; p[1] = 28; p[2] = 24; p[3] = 255
            }
        }
        let boxX = ((phase * 73) % max(1, width - 160))
        let boxY = ((phase * 47) % max(1, height - 100))
        for y in boxY..<min(height, boxY + 90) {
            let row = base.advanced(by: y * bpr)
            for x in boxX..<min(width, boxX + 150) {
                let p = row.advanced(by: x * 4)
                p[0] = 230; p[1] = 180; p[2] = 60; p[3] = 255
            }
        }
        return buffer
    }

    private static func encodeCGImageToJPEG(cgImage: CGImage, quality: Double) -> Data? {
        let outData = NSMutableData()
        guard let dest = CGImageDestinationCreateWithData(outData, UTType.jpeg.identifier as CFString, 1, nil) else {
            return nil
        }
        let opts: [CFString: Any] = [
            kCGImageDestinationLossyCompressionQuality: quality
        ]
        CGImageDestinationAddImage(dest, cgImage, opts as CFDictionary)
        guard CGImageDestinationFinalize(dest) else {
            return nil
        }
        return outData as Data
    }
}
