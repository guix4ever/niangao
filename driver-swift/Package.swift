// swift-tools-version: 5.9
import PackageDescription

let package = Package(
    name: "NiangaoDriver",
    platforms: [
        .macOS(.v13)
    ],
    products: [
        .executable(name: "niangao-driver", targets: ["NiangaoDriver"])
    ],
    targets: [
        .executableTarget(
            name: "NiangaoDriver",
            path: "Sources/NiangaoDriver",
            linkerSettings: [
                .linkedFramework("AppKit"),
                .linkedFramework("Carbon"),
                .linkedFramework("Vision"),
                .linkedFramework("ScreenCaptureKit"),
                .linkedFramework("CoreGraphics"),
                .linkedFramework("CoreMedia"),
                .linkedFramework("CoreVideo"),
                .linkedFramework("ApplicationServices"),
                .linkedFramework("AVFoundation")
            ]
        )
    ]
)
