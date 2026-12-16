import AppKit
import CoreGraphics
import Foundation

public struct WindowInfo: Codable {
    public let windowId: UInt32
    public let pid: Int
    public let appName: String
    public let bundleOrExe: String?
    public let title: String?
    public let frame: LogicalRect
    public let isFrontmost: Bool

    enum CodingKeys: String, CodingKey {
        case pid, title, frame
        case windowId = "window_id"
        case appName = "app_name"
        case bundleOrExe = "bundle_or_exe"
        case isFrontmost = "is_frontmost"
    }
}

enum WindowScannerAndPrivacy {
    static func listVisibleWindows(syntheticMode: Bool, logicalScreenSize: CGSize) -> [WindowInfo] {
        if syntheticMode {
            return [
                WindowInfo(
                    windowId: 101,
                    pid: 4100,
                    appName: "WeChat",
                    bundleOrExe: "com.tencent.xinWeChat",
                    title: "微信",
                    frame: LogicalRect(x: 40, y: 30, w: 320, h: 280),
                    isFrontmost: true
                ),
                WindowInfo(
                    windowId: 102,
                    pid: 4200,
                    appName: "Safari",
                    bundleOrExe: "com.apple.Safari",
                    title: "Documentation",
                    frame: LogicalRect(x: 240, y: 80, w: 360, h: 290),
                    isFrontmost: false
                )
            ]
        }

        let selfPID = Int(ProcessInfo.processInfo.processIdentifier)
        let frontPID = Int(NSWorkspace.shared.frontmostApplication?.processIdentifier ?? -1)
        let opts: CGWindowListOption = [.optionOnScreenOnly, .excludeDesktopElements]
        guard let rawList = CGWindowListCopyWindowInfo(opts, kCGNullWindowID) as? [[String: Any]] else {
            return []
        }

        var appBundleCache: [Int: String] = [:]
        var results: [WindowInfo] = []

        for item in rawList {
            let layer = item[kCGWindowLayer as String] as? Int ?? -1
            if layer != 0 {
                continue
            }
            let pid = item[kCGWindowOwnerPID as String] as? Int ?? 0
            if pid <= 0 || pid == selfPID {
                continue
            }
            guard let boundsDict = item[kCGWindowBounds as String] as? [String: Any],
                  let rect = CGRect(dictionaryRepresentation: boundsDict as CFDictionary) else {
                continue
            }
            if rect.width < 48 || rect.height < 48 {
                continue
            }
            let winID = item[kCGWindowNumber as String] as? UInt32 ?? 0
            let ownerName = item[kCGWindowOwnerName as String] as? String ?? "Unknown"
            let title = item[kCGWindowName as String] as? String

            let bundleID: String?
            if let cached = appBundleCache[pid] {
                bundleID = cached.isEmpty ? nil : cached
            } else {
                let bid = NSRunningApplication(processIdentifier: pid_t(pid))?.bundleIdentifier ?? ""
                appBundleCache[pid] = bid
                bundleID = bid.isEmpty ? nil : bid
            }

            results.append(WindowInfo(
                windowId: winID,
                pid: pid,
                appName: ownerName,
                bundleOrExe: bundleID,
                title: title,
                frame: LogicalRect(
                    x: Double(rect.origin.x),
                    y: Double(rect.origin.y),
                    w: Double(rect.size.width),
                    h: Double(rect.size.height)
                ),
                isFrontmost: (pid == frontPID)
            ))
        }
        return results
    }

    static func matchingAllowedRects(
        privacyApp: String?,
        privacyWindowId: UInt32?,
        syntheticMode: Bool,
        logicalScreenSize: CGSize
    ) -> [CGRect]? {
        let trimmedApp = (privacyApp ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        let winID = privacyWindowId ?? 0
        if trimmedApp.isEmpty && winID == 0 {
            return nil
        }

        let needle = trimmedApp.lowercased()
        let wins = listVisibleWindows(syntheticMode: syntheticMode, logicalScreenSize: logicalScreenSize)
        var allowed: [CGRect] = []
        for w in wins {
            var matched = false
            if winID > 0 && w.windowId == winID {
                matched = true
            } else if !needle.isEmpty {
                if w.appName.lowercased().contains(needle) ||
                   (w.bundleOrExe?.lowercased().contains(needle) ?? false) ||
                   (w.title?.lowercased().contains(needle) ?? false) {
                    matched = true
                }
            }
            if matched {
                allowed.append(CGRect(x: w.frame.x, y: w.frame.y, width: w.frame.w, height: w.frame.h))
            }
        }
        return allowed
    }

    /// Creates a privacy-redacted copy of `cgImage` where every pixel outside `allowedLogicalRects`
    /// is painted dark slate (#0B0D12), ensuring non-target windows never leave the host.
    static func applyPrivacyMask(
        to cgImage: CGImage,
        logicalScreenSize: CGSize,
        allowedLogicalRects: [CGRect]
    ) -> CGImage? {
        let imgW = cgImage.width
        let imgH = cgImage.height
        guard imgW > 0, imgH > 0 else { return nil }

        let colorSpace = CGColorSpaceCreateDeviceRGB()
        guard let ctx = CGContext(
            data: nil,
            width: imgW,
            height: imgH,
            bitsPerComponent: 8,
            bytesPerRow: imgW * 4,
            space: colorSpace,
            bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
        ) else {
            return nil
        }

        // Fill entire canvas with privacy dark slate (#0B0D12)
        ctx.setFillColor(red: 11.0 / 255.0, green: 13.0 / 255.0, blue: 18.0 / 255.0, alpha: 1.0)
        ctx.fill(CGRect(x: 0, y: 0, width: imgW, height: imgH))

        guard !allowedLogicalRects.isEmpty else {
            return ctx.makeImage()
        }

        let sw = max(1.0, Double(logicalScreenSize.width))
        let sh = max(1.0, Double(logicalScreenSize.height))
        let scaleX = Double(imgW) / sw
        let scaleY = Double(imgH) / sh

        // CoreGraphics bitmap context has bottom-left Y=0, while logical window rects have top-left Y=0
        var cgClipRects: [CGRect] = []
        for r in allowedLogicalRects {
            let pxX = Double(r.origin.x) * scaleX
            let pxW = Double(r.size.width) * scaleX
            let pxH = Double(r.size.height) * scaleY
            let pxBottomY = Double(imgH) - (Double(r.origin.y) * scaleY) - pxH
            let clipped = CGRect(x: pxX, y: pxBottomY, width: pxW, height: pxH)
                .intersection(CGRect(x: 0, y: 0, width: imgW, height: imgH))
            if !clipped.isNull && !clipped.isEmpty {
                cgClipRects.append(clipped)
            }
        }

        if !cgClipRects.isEmpty {
            ctx.saveGState()
            ctx.clip(to: cgClipRects)
            ctx.draw(cgImage, in: CGRect(x: 0, y: 0, width: imgW, height: imgH))
            ctx.restoreGState()
        }

        return ctx.makeImage()
    }
}
