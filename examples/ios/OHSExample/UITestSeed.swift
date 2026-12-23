// SPDX-License-Identifier: AGPL-3.0-only

#if DEBUG
import Foundation
import HealthKit
import OpenHealthSync
import OpenHealthSyncHealthKit
import SwiftUI

/// UI test support, compiled into debug builds only.
///
/// The simulator's Health store starts empty and has no command to add data. When the UI test
/// launches the app with `OHS_UI_TEST_SEED_BPM` (comma separated heart rates), "Allow Health
/// access" also asks to write heart rate and saves one reading per value, a minute apart, the
/// last one now. Without that variable, and in every release build, the app never writes to
/// Health.
///
/// With `OHS_UITEST_REQUEST_ALL_TYPES=1` the app asks for read access to every type the SDK
/// supports (`HealthKitSync.allSupportedTypes`) at launch, so a test can check that HealthKit
/// accepts the whole list and shows its permission sheet.
///
/// With `OHS_UITEST_SYNC_MORE_TYPES=1` the app asks for the types of before the biomarkers
/// (`HealthKitSync.typesBeforeBiomarkers`) at launch, then syncs every type the SDK supports,
/// so a test can check that the types never asked for are skipped.
enum UITestSeed {
    static let environmentKey = "OHS_UI_TEST_SEED_BPM"

    static let requestAllTypesKey = "OHS_UITEST_REQUEST_ALL_TYPES"

    /// True when the UI test asks the app to request every supported type at launch.
    static var requestsAllTypes: Bool {
        return ProcessInfo.processInfo.environment[requestAllTypesKey] == "1"
    }

    static let syncMoreTypesKey = "OHS_UITEST_SYNC_MORE_TYPES"

    /// True when the UI test asks the app to sync more types than it asks for at launch.
    static var syncsMoreTypes: Bool {
        return ProcessInfo.processInfo.environment[syncMoreTypesKey] == "1"
    }

    /// A sync that needs no server and leaves the app's own anchors alone, so a test does not
    /// depend on the samples the simulator holds: every upload is answered as stored.
    @MainActor
    static func syncWithoutServer(store: HKHealthStore) -> HealthKitSync {
        let client = OHSClient(
            baseURL: URL(string: AppModel.defaultServerURL)!, tokenProvider: { "none" }, transport: NoServer())
        return HealthKitSync(store: store, client: client, anchors: InMemoryAnchorStore())
    }

    /// The heart rates to write, or nil when the app was not launched by the UI test.
    static var heartRates: [Double]? {
        guard let raw = ProcessInfo.processInfo.environment[environmentKey] else {
            return nil
        }
        let values = raw.split(separator: ",").compactMap { Double($0.trimmingCharacters(in: .whitespaces)) }
        return values.isEmpty ? nil : values
    }

    /// Asks for write access to heart rate together with read access to `read`, in one sheet,
    /// then saves the readings. Throws when HealthKit refuses the save (access declined).
    /// `read` is the set the SDK asks for (HealthKitSync.authorizationTypes), parents of the
    /// series types included.
    static func authorizeAndWrite(_ heartRates: [Double], store: HKHealthStore, read: Set<HKObjectType>) async throws {
        let heartRate = HKQuantityType(.heartRate)
        try await store.requestAuthorization(toShare: [heartRate], read: read)
        let unit = HKUnit.count().unitDivided(by: .minute())
        let now = Date()
        let samples = heartRates.enumerated().map { index, value in
            let date = now.addingTimeInterval(TimeInterval(index - heartRates.count + 1) * 60)
            return HKQuantitySample(
                type: heartRate,
                quantity: HKQuantity(unit: unit, doubleValue: value),
                start: date,
                end: date)
        }
        try await store.save(samples)
    }
}

/// Answers every upload as a server that stored it.
private struct NoServer: HTTPTransport {
    func send(_ request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let response = HTTPURLResponse(
            url: request.url!, statusCode: 200, httpVersion: nil,
            headerFields: ["Content-Type": "application/json"])!
        return (Data(#"{"key":"none","duplicate":false}"#.utf8), response)
    }
}

/// Runs the request the UI test launched the app with, once the window is active: HealthKit
/// has nowhere to show its sheet before. The notice also stays at the bottom of the screen,
/// because its row in the list is off screen, where a UI test cannot see it.
struct UITestRequest: ViewModifier {
    @ObservedObject var model: AppModel

    func body(content: Content) -> some View {
        if UITestSeed.requestsAllTypes || UITestSeed.syncsMoreTypes {
            content
                .safeAreaInset(edge: .bottom) {
                    if let notice = model.notice {
                        Text(notice)
                            .accessibilityIdentifier("uiTestNotice")
                    }
                }
                .task {
                    while UIApplication.shared.applicationState != .active, !Task.isCancelled {
                        try? await Task.sleep(nanoseconds: 100_000_000)
                    }
                    if UITestSeed.requestsAllTypes {
                        await model.requestAllTypesForUITest()
                    } else {
                        await model.syncMoreTypesThanAskedForUITest()
                    }
                }
        } else {
            content
        }
    }
}
#endif
