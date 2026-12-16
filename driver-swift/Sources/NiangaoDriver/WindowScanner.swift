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

enum WindowScanner {
    static func listVisibleWindows(syntheticMode: Bool) -> [WindowInfo] {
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
}
