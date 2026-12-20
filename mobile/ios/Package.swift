// swift-tools-version: 6.0
import PackageDescription

let package = Package(
    name: "SDNCompanionKit",
    platforms: [
        .iOS(.v17),
        .macOS(.v14),
    ],
    products: [
        .library(
            name: "SDNCompanionKit",
            targets: ["SDNCompanionKit"]
        ),
        .executable(
            name: "SDNCompanionE2E",
            targets: ["SDNCompanionE2E"]
        ),
    ],
    targets: [
        .binaryTarget(
            name: "CSDNCore",
            path: "build/SDNCore.xcframework"
        ),
        .target(
            name: "SDNCompanionKit",
            dependencies: ["CSDNCore"],
            path: "Sources/SDNCompanionKit",
            linkerSettings: [
                .linkedLibrary("c++"),
            ]
        ),
        .executableTarget(
            name: "SDNCompanionE2E",
            dependencies: ["SDNCompanionKit"],
            path: "Sources/SDNCompanionE2E"
        ),
    ]
)
