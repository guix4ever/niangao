import AppKit
import CoreGraphics
import Foundation
import ImageIO
import UniformTypeIdentifiers
import Vision

public struct OCRTextMatch: Codable {
    public let text: String
    public let confidence: Double
    /// Center point in target coordinate space (pixels of analyzed image or logical screen points)
    public let centerX: Double
    public let centerY: Double
    public let frame: LogicalRect

    enum CodingKeys: String, CodingKey {
        case text, confidence, frame
        case centerX = "center_x"
        case centerY = "center_y"
    }
}

/// Provides two zero-API-cost visual grounding enhancements for general multimodal models:
/// 1. `CalibrationGridRenderer`: overlays 100px major / 50px minor pixel ruler lines + coordinate labels + cursor crosshair
///    ONLY onto the image sent to the VLM (works on icon-only buttons, sliders, and custom canvases with zero OCR dependency!).
/// 2. `VisionTextLocator`: runs macOS on-device Neural Engine `VNRecognizeTextRequest` (`zh-Hans` + `en-US`) in ~25ms
///    to locate exact 1px text centers and verify post-click window titles (`expect_text`) without an extra LLM round-trip!
enum CalibrationGridRenderer {
    static func renderCalibratedJPEG(
        from cgImage: CGImage,
        logicalWidth: Int? = nil,
        logicalHeight: Int? = nil,
        cursorPoint: CGPoint? = nil,
        majorStep: Int = 100,
        minorStep: Int = 50,
        quality: Double = 0.80
    ) -> Data? {
        let w = cgImage.width
        let h = cgImage.height
        guard w > 0 && h > 0 else { return nil }

        let coordW = Double(logicalWidth ?? w)
        let coordH = Double(logicalHeight ?? h)
        let scaleX = Double(w) / max(1.0, coordW)
        let scaleY = Double(h) / max(1.0, coordH)

        let colorSpace = CGColorSpaceCreateDeviceRGB()
        guard let ctx = CGContext(
            data: nil,
            width: w,
            height: h,
            bitsPerComponent: 8,
            bytesPerRow: 0,
            space: colorSpace,
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ) else {
            return nil
        }

        // Draw base screenshot (CGContext default origin is bottom-left)
        ctx.draw(cgImage, in: CGRect(x: 0, y: 0, width: w, height: h))

        // Flip to top-left origin so ruler labels and lines match GUI top-left coordinates 1:1
        let nsCtx = NSGraphicsContext(cgContext: ctx, flipped: true)
        NSGraphicsContext.saveGraphicsState()
        NSGraphicsContext.current = nsCtx
        ctx.saveGState()
        ctx.translateBy(x: 0, y: CGFloat(h))
        ctx.scaleBy(x: 1, y: -1)

        // 1. Minor grid lines (every 50 coord units, very subtle dashed line)
        if minorStep > 0 {
            ctx.saveGState()
            ctx.setStrokeColor(CGColor(red: 0.0, green: 0.85, blue: 1.0, alpha: 0.18))
            ctx.setLineWidth(1.0)
            ctx.setLineDash(phase: 0, lengths: [3, 5])
            var lx = minorStep
            while Double(lx) < coordW {
                if lx % majorStep != 0 {
                    let px = CGFloat(Double(lx) * scaleX)
                    ctx.move(to: CGPoint(x: px, y: 0))
                    ctx.addLine(to: CGPoint(x: px, y: CGFloat(h)))
                }
                lx += minorStep
            }
            var ly = minorStep
            while Double(ly) < coordH {
                if ly % majorStep != 0 {
                    let py = CGFloat(Double(ly) * scaleY)
                    ctx.move(to: CGPoint(x: 0, y: py))
                    ctx.addLine(to: CGPoint(x: CGFloat(w), y: py))
                }
                ly += minorStep
            }
            ctx.strokePath()
            ctx.restoreGState()
        }

        // 2. Major grid lines (every 100 coord units) + high-contrast ruler labels along top & left edges
        ctx.saveGState()
        ctx.setStrokeColor(CGColor(red: 1.0, green: 0.22, blue: 0.35, alpha: 0.38))
        ctx.setLineWidth(1.2)
        var mx = majorStep
        while Double(mx) < coordW {
            let px = CGFloat(Double(mx) * scaleX)
            ctx.move(to: CGPoint(x: px, y: 0))
            ctx.addLine(to: CGPoint(x: px, y: CGFloat(h)))
            mx += majorStep
        }
        var my = majorStep
        while Double(my) < coordH {
            let py = CGFloat(Double(my) * scaleY)
            ctx.move(to: CGPoint(x: 0, y: py))
            ctx.addLine(to: CGPoint(x: CGFloat(w), y: py))
            my += majorStep
        }
        ctx.strokePath()
        ctx.restoreGState()

        let labelAttrs: [NSAttributedString.Key: Any] = [
            .font: NSFont.monospacedDigitSystemFont(ofSize: max(10, CGFloat(11.0 * min(scaleX, scaleY))), weight: .bold),
            .foregroundColor: NSColor.white
        ]

        mx = majorStep
        while Double(mx) < coordW {
            let px = CGFloat(Double(mx) * scaleX)
            drawRulerBadge("X:\(mx)", at: CGPoint(x: px + 2, y: 3), attrs: labelAttrs, in: ctx)
            mx += majorStep
        }
        my = majorStep
        while Double(my) < coordH {
            let py = CGFloat(Double(my) * scaleY)
            drawRulerBadge("Y:\(my)", at: CGPoint(x: 3, y: py + 2), attrs: labelAttrs, in: ctx)
            // Also repeat Y ruler near middle-left (x=260) so sidebar -> main pane eye scan never drifts!
            if Double(w) > 500 * scaleX {
                drawRulerBadge("\(my)", at: CGPoint(x: CGFloat(260.0 * scaleX), y: py + 2), attrs: labelAttrs, in: ctx)
            }
            my += majorStep
        }

        // 3. Red crosshair feedback for current virtual cursor position (enables closed-loop visual cursor servoing!)
        if let cur = cursorPoint {
            let cx = CGFloat(Double(cur.x) * scaleX)
            let cy = CGFloat(Double(cur.y) * scaleY)
            ctx.saveGState()
            ctx.setStrokeColor(CGColor(red: 1.0, green: 0.15, blue: 0.15, alpha: 0.95))
            ctx.setLineWidth(2.2)
            ctx.strokeEllipse(in: CGRect(x: cx - 12, y: cy - 12, width: 24, height: 24))
            ctx.move(to: CGPoint(x: cx - 18, y: cy))
            ctx.addLine(to: CGPoint(x: cx + 18, y: cy))
            ctx.move(to: CGPoint(x: cx, y: cy - 18))
            ctx.addLine(to: CGPoint(x: cx, y: cy + 18))
            ctx.strokePath()
            ctx.restoreGState()
        }

        ctx.restoreGState()
        NSGraphicsContext.restoreGraphicsState()

        guard let outCG = ctx.makeImage() else { return nil }
        let outData = NSMutableData()
        guard let dest = CGImageDestinationCreateWithData(outData, UTType.jpeg.identifier as CFString, 1, nil) else {
            return nil
        }
        CGImageDestinationAddImage(dest, outCG, [kCGImageDestinationLossyCompressionQuality: quality] as CFDictionary)
        guard CGImageDestinationFinalize(dest) else { return nil }
        return outData as Data
    }

    private static func drawRulerBadge(
        _ text: String,
        at origin: CGPoint,
        attrs: [NSAttributedString.Key: Any],
        in ctx: CGContext
    ) {
        let s = NSAttributedString(string: text, attributes: attrs)
        let sz = s.size()
        let rect = CGRect(x: origin.x, y: origin.y, width: sz.width + 6, height: sz.height + 2)
        ctx.saveGState()
        ctx.setFillColor(CGColor(red: 0.08, green: 0.08, blue: 0.10, alpha: 0.82))
        ctx.fill(rect)
        ctx.restoreGState()
        s.draw(at: CGPoint(x: origin.x + 3, y: origin.y + 1))
    }
}

enum VisionTextLocator {
    /// Recognizes all visible Chinese & English text boxes in `cgImage` using macOS on-device Vision framework,
    /// mapping bounding boxes into `(targetWidth, targetHeight)` top-left coordinates.
    static func recognize(
        in cgImage: CGImage,
        targetWidth: Double,
        targetHeight: Double,
        filterSubstring: String? = nil,
        fastMode: Bool = false
    ) -> [OCRTextMatch] {
        var matches: [OCRTextMatch] = []
        let req = VNRecognizeTextRequest { request, _ in
            guard let results = request.results as? [VNRecognizedTextObservation] else { return }
            let query = filterSubstring?.trimmingCharacters(in: .whitespacesAndNewlines).lowercased() ?? ""

            for obs in results {
                guard let top = obs.topCandidates(1).first else { continue }
                let str = top.string.trimmingCharacters(in: .whitespacesAndNewlines)
                if str.isEmpty { continue }
                if !query.isEmpty && !str.lowercased().contains(query) {
                    continue
                }

                // Vision normalized bbox has bottom-left origin (0,0); convert to top-left GUI coordinates!
                let bb = obs.boundingBox
                let x = bb.origin.x * targetWidth
                let y = (1.0 - bb.origin.y - bb.size.height) * targetHeight
                let w = bb.size.width * targetWidth
                let h = bb.size.height * targetHeight

                // If query is a substring of a longer recognized line, estimate horizontal center proportionally along the line
                var cx = x + w / 2.0
                if !query.isEmpty, str.count > query.count,
                   let range = str.lowercased().range(of: query) {
                    let startIdx = str.distance(from: str.startIndex, to: range.lowerBound)
                    let midRatio = (Double(startIdx) + Double(query.count) / 2.0) / Double(max(1, str.count))
                    cx = x + w * midRatio
                }
                let cy = y + h / 2.0

                matches.append(OCRTextMatch(
                    text: str,
                    confidence: Double((top.confidence * 1000).rounded() / 1000),
                    centerX: (cx * 10).rounded() / 10,
                    centerY: (cy * 10).rounded() / 10,
                    frame: LogicalRect(
                        x: x.rounded(),
                        y: y.rounded(),
                        w: w.rounded(),
                        h: h.rounded()
                    )
                ))
            }
        }
        req.recognitionLevel = fastMode ? .fast : .accurate
        req.usesLanguageCorrection = false
        req.recognitionLanguages = ["zh-Hans", "en-US"]

        let handler = VNImageRequestHandler(cgImage: cgImage, options: [:])
        try? handler.perform([req])

        // Sort Top-to-Bottom, Left-to-Right for deterministic reading order
        matches.sort {
            if abs($0.centerY - $1.centerY) > 10 {
                return $0.centerY < $1.centerY
            }
            return $0.centerX < $1.centerX
        }
        return matches
    }
}
