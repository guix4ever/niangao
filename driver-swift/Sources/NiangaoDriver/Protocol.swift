import Foundation

// MARK: - Normalized / Logical Screen Geometry

public struct DirtyRect: Codable {
    public let x: Int
    public let y: Int
    public let w: Int
    public let h: Int
}

public struct PermissionStatus: Codable {
    public let screenRecording: Bool
    public let accessibility: Bool

    enum CodingKeys: String, CodingKey {
        case screenRecording = "screen_recording"
        case accessibility = "accessibility"
    }
}

public struct LogicalRect: Codable {
    public let x: Double
    public let y: Double
    public let w: Double
    public let h: Double

    public init(x: Double, y: Double, w: Double, h: Double) {
        self.x = x
        self.y = y
        self.w = w
        self.h = h
    }
}

/// Semantic metadata, snapped coordinates & AX action outcome from `AXSnapProbe`.
public struct AXHitInfo: Codable {
    public let role: String
    public let subrole: String?
    public let title: String?
    public let frame: LogicalRect?
    public let snapped: Bool
    public let originalX: Double
    public let originalY: Double
    public let resolvedX: Double
    public let resolvedY: Double
    public let probeLatencyUs: Double
    /// True if `AXUIElementPerformAction(kAXPressAction)` directly actuated the control without moving the physical mouse!
    public var axActionPerformed: Bool? = nil

    enum CodingKeys: String, CodingKey {
        case role, subrole, title, frame, snapped
        case originalX = "original_x"
        case originalY = "original_y"
        case resolvedX = "resolved_x"
        case resolvedY = "resolved_y"
        case probeLatencyUs = "probe_latency_us"
        case axActionPerformed = "ax_action_performed"
    }
}

/// Independent virtual AI cursor rendered on the transparent OverlayWindow without moving the physical HID mouse.
public struct VirtualCursorSpec: Codable {
    public let x: Double
    public let y: Double
    public let label: String?
    public let color: String?
    public let visible: Bool?
    public let pulse: Bool?
}

/// Request payload for high-resolution Retina ROI crop around `(x, y)` or an explicit logical rect.
public struct ROICropRequest: Codable {
    public let x: Double
    public let y: Double
    public let w: Double?
    public let h: Double?
}

/// Result payload returned by `crop_roi`.
public struct ROICropResult: Codable {
    public let logicalRect: LogicalRect
    public let pixelWidth: Int
    public let pixelHeight: Int
    public let jpegBase64: String

    enum CodingKeys: String, CodingKey {
        case logicalRect = "logical_rect"
        case pixelWidth = "pixel_width"
        case pixelHeight = "pixel_height"
        case jpegBase64 = "jpeg_base64"
    }
}

/// High-risk action prompt displayed directly on the floating macOS panel (`[允许执行]` / `[拒绝]`).
public struct ConfirmPromptSpec: Codable {
    public let promptId: String
    public let ruleId: String
    public let reason: String
    public let actionSummary: String

    enum CodingKeys: String, CodingKey {
        case promptId = "prompt_id"
        case ruleId = "rule_id"
        case reason
        case actionSummary = "action_summary"
    }
}

// MARK: - Go -> Swift Commands (NDJSON)

public struct AnnotationSpec: Codable {
    public var id: String
    /// "box" | "point" | "arrow"
    public var kind: String
    public var x: Double
    public var y: Double
    public var w: Double?
    public var h: Double?
    public var toX: Double?
    public var toY: Double?
    public var label: String?
    public var color: String?
    public var ttlMs: Int?
    public var windowId: UInt32?

    enum CodingKeys: String, CodingKey {
        case id, kind, x, y, w, h, label, color
        case toX = "to_x"
        case toY = "to_y"
        case ttlMs = "ttl_ms"
        case windowId = "window_id"
    }
}

public struct GUIActionSpec: Codable {
    /// "move" | "click" | "double_click" | "right_click" | "drag" | "type" | "key" | "scroll"
    public let kind: String
    /// Optional indexed UI element ID from `frame.ui_elements` (100% exact target without pixel coordinate guessing!).
    public let elementId: Int?
    public let x: Double?
    public let y: Double?
    public let toX: Double?
    public let toY: Double?
    public let text: String?
    public let key: String?
    public let modifiers: [String]?
    public let deltaX: Int32?
    public let deltaY: Int32?
    public let axSnap: Bool?
    /// Defaults to true on "click": tries `AXUIElementPerformAction(kAXPressAction)` first so physical mouse never flickers!
    public let preferAxAction: Bool?
    public let physicalMove: Bool?
    public let background: Bool?
    public let targetText: String?
    public let ocrIndex: Int?
    public let targetLabel: String?
    /// Optional local post-action text assertion verified via AX + on-device Vision OCR before subsequent batch steps proceed!
    public let expectText: String?

    enum CodingKeys: String, CodingKey {
        case kind, x, y, text, key, modifiers, background
        case elementId = "element_id"
        case targetText = "target_text"
        case ocrIndex = "ocr_index"
        case toX = "to_x"
        case toY = "to_y"
        case deltaX = "delta_x"
        case deltaY = "delta_y"
        case axSnap = "ax_snap"
        case preferAxAction = "prefer_ax_action"
        case physicalMove = "physical_move"
        case targetLabel = "target_label"
        case expectText = "expect_text"
    }
}

public struct DriverConfigSpec: Codable {
    public let fps: Int?
    public let diffThreshold: Double?
    public let jpegQuality: Double?
    public let maxDimension: Int?
    public let heartbeatMs: Int?
    public let enableMic: Bool?
    public let dryRun: Bool?
    public let showLauncher: Bool?
    public let drawGrid: Bool?
    public let privacyApp: String?
    public let privacyWindowId: UInt32?
    public let clearPrivacy: Bool?
    public let forceSecureInputForTest: Bool?

    enum CodingKeys: String, CodingKey {
        case fps
        case diffThreshold = "diff_threshold"
        case jpegQuality = "jpeg_quality"
        case maxDimension = "max_dimension"
        case heartbeatMs = "heartbeat_ms"
        case enableMic = "enable_mic"
        case dryRun = "dry_run"
        case showLauncher = "show_launcher"
        case drawGrid = "draw_grid"
        case privacyApp = "privacy_app"
        case privacyWindowId = "privacy_window_id"
        case clearPrivacy = "clear_privacy"
        case forceSecureInputForTest = "force_secure_input_for_test"
    }
}

public struct WindowMoveTestSpec: Codable {
    public let windowId: UInt32
    public let dx: Double
    public let dy: Double

    enum CodingKeys: String, CodingKey {
        case windowId = "window_id"
        case dx, dy
    }
}

public struct DriverCommand: Codable {
    /// "configure" | "annotate" | "clear_annotations" | "annotations_snapshot" | "simulate_window_move" |
    /// "virtual_cursor" | "ax_probe" | "list_elements" | "synthetic_mutate_ax" | "crop_roi" |
    /// "toggle_launcher" | "prompt_confirm" | "cancel_confirm" | "synthetic_submit_goal" | "synthetic_confirm_reply" |
    /// "status_hud" | "execute" | "resume_control" | "synthetic_test_preempt" | "ping" | "shutdown"
    public let cmd: String
    public let reqId: String?
    public let config: DriverConfigSpec?
    public let annotations: [AnnotationSpec]?
    public let windowMove: WindowMoveTestSpec?
    public let virtualCursor: VirtualCursorSpec?
    public let roi: ROICropRequest?
    public let confirmPrompt: ConfirmPromptSpec?
    public let syntheticText: String?
    public let syntheticApproved: Bool?
    public let ocrQuery: String?
    public let hudText: String?
    public let hudState: String?
    public let action: GUIActionSpec?

    enum CodingKeys: String, CodingKey {
        case cmd, config, annotations, action, roi
        case reqId = "req_id"
        case windowMove = "window_move"
        case virtualCursor = "virtual_cursor"
        case confirmPrompt = "confirm_prompt"
        case syntheticText = "synthetic_text"
        case syntheticApproved = "synthetic_approved"
        case ocrQuery = "ocr_query"
        case hudText = "hud_text"
        case hudState = "hud_state"
    }
}

// MARK: - Swift -> Go Events (NDJSON)

public struct DriverEvent: Codable {
    /// "hello" | "frame" | "audio_chunk" | "preempted" | "user_goal" | "confirm_reply" | "action_result" | "pong" | "error"
    public let type: String
    public var reqId: String? = nil
    public var timestampMs: Int64 = Int64(Date().timeIntervalSince1970 * 1000)

    // hello fields
    public var platform: String? = nil
    public var ocrBackend: String? = nil
    public var privacyScope: String? = nil
    public var screenWidth: Int? = nil
    public var screenHeight: Int? = nil
    public var scaleFactor: Double? = nil
    public var permissions: PermissionStatus? = nil

    // frame fields
    public var seq: UInt64? = nil
    public var frameWidth: Int? = nil
    public var frameHeight: Int? = nil
    public var changedRatio: Double? = nil
    public var dirtyRects: [DirtyRect]? = nil
    public var jpegBase64: String? = nil
    public var uiElements: [IndexedUIElement]? = nil
    public var uiElementsDiff: String? = nil
    public var activeAnnotations: [AnnotationSpec]? = nil

    // audio fields
    public var sampleRate: Int? = nil
    public var pcm16Base64: String? = nil

    // preemption fields
    public var reason: String? = nil
    public var cursorX: Double? = nil
    public var cursorY: Double? = nil
    public var releasedModifiers: Bool? = nil

    // floating launcher user_goal / confirm_reply fields
    public var text: String? = nil
    public var promptId: String? = nil
    public var approved: Bool? = nil

    // action_result / ax_probe / virtual_cursor / crop_roi fields
    public var ok: Bool? = nil
    public var error: String? = nil
    public var latencyMs: Double? = nil
    /// "ax_press" | "virtual_cursor" | "cgevent" | "dry_run"
    public var executionMethod: String? = nil
    public var axHit: AXHitInfo? = nil
    public var virtualCursor: VirtualCursorSpec? = nil
    public var roiCrop: ROICropResult? = nil
    public var ocrMatches: [OCRTextMatch]? = nil
    public var windows: [WindowInfo]? = nil

    enum CodingKeys: String, CodingKey {
        case type, platform, permissions, seq, reason, text, approved, ok, error, windows
        case ocrBackend = "ocr_backend"
        case privacyScope = "privacy_scope"
        case reqId = "req_id"
        case timestampMs = "timestamp_ms"
        case screenWidth = "screen_width"
        case screenHeight = "screen_height"
        case scaleFactor = "scale_factor"
        case frameWidth = "frame_width"
        case frameHeight = "frame_height"
        case changedRatio = "changed_ratio"
        case dirtyRects = "dirty_rects"
        case jpegBase64 = "jpeg_base64"
        case uiElements = "ui_elements"
        case uiElementsDiff = "ui_elements_diff"
        case activeAnnotations = "active_annotations"
        case sampleRate = "sample_rate"
        case pcm16Base64 = "pcm16_base64"
        case cursorX = "cursor_x"
        case cursorY = "cursor_y"
        case releasedModifiers = "released_modifiers"
        case promptId = "prompt_id"
        case latencyMs = "latency_ms"
        case executionMethod = "execution_method"
        case axHit = "ax_hit"
        case virtualCursor = "virtual_cursor"
        case roiCrop = "roi_crop"
        case ocrMatches = "ocr_matches"
    }
}
