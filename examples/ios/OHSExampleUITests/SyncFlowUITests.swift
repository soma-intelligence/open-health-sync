// SPDX-License-Identifier: AGPL-3.0-only

import XCTest

/// The whole app against a live server, on a simulator: Settings, the Health access sheet, a
/// first sync that uploads the seeded heart rates and a second sync that finds nothing new.
///
/// test/e2e/apps.sh runs it and then reads the samples back with the tenant key. xcodebuild
/// passes it three variables (as TEST_RUNNER_OHS_URL and so on), and it is skipped without them:
///   OHS_URL    the server as the simulator sees it, for example http://localhost:8080
///   OHS_TOKEN  a user token with the upload scope
///   OHS_BPM    comma separated heart rates the app writes to Health before syncing
final class SyncFlowUITests: XCTestCase {
    private let timeout: TimeInterval = 60
    /// The Health sheet needs longer: the Health service of a simulator that has just booted
    /// answers after about 40 seconds, more on a loaded machine, and a request waits for it.
    private let sheetTimeout: TimeInterval = 180

    /// The button of the Health sheet that turns every type on: "Turn On All", and
    /// "Select All 197 Topics" since iOS 27.
    private let turnOnAll = NSPredicate(
        format: "label == %@ OR label BEGINSWITH %@ OR identifier == %@",
        "Turn On All", "Select All", "UIA.Health.AuthSheet.AllCategoryButton")

    override func setUpWithError() throws {
        continueAfterFailure = false
    }

    func testSettingsAccessAndTwoSyncs() throws {
        let env = ProcessInfo.processInfo.environment
        guard let url = env["OHS_URL"], let token = env["OHS_TOKEN"], let bpm = env["OHS_BPM"],
              !url.isEmpty, !token.isEmpty, !bpm.isEmpty
        else {
            throw XCTSkip("needs OHS_URL, OHS_TOKEN and OHS_BPM (test/e2e/apps.sh)")
        }

        let app = XCUIApplication()
        app.launchEnvironment["OHS_UI_TEST_SEED_BPM"] = bpm
        app.launch()

        // Settings: replace the URL, paste the token, save.
        app.buttons["Settings"].tap()
        let urlField = app.textFields["serverURL"]
        XCTAssertTrue(urlField.waitForExistence(timeout: timeout))
        urlField.tap()
        let current = urlField.value as? String ?? ""
        urlField.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: current.count))
        urlField.typeText(url)
        let tokenField = app.secureTextFields["userToken"]
        tokenField.tap()
        tokenField.typeText(token)
        app.buttons["Save"].tap()
        waitUntilGone(urlField, app)
        XCTAssertFalse(app.staticTexts["Add the server URL and a user token first."].exists, dump(app))

        // Health access: the system sheet, every type on. A tap made while the Settings sheet
        // is still sliding away can be lost, so wait for it to go and for the button to be
        // reachable, and tap again if the request never started (the section is disabled
        // while a request runs).
        waitUntilGone(app.navigationBars["Settings"], app)
        let allow = app.buttons["Allow Health access"]
        XCTAssertTrue(scrollUntilExists(allow, in: app, towardTop: true), dump(app))
        allow.tap()
        tapTurnOnAllInHealthSheet(app, retapping: allow)
        // The button is enabled again once the request ended.
        allowInHealthSheet(app, until: { allow.exists && allow.isEnabled && allow.isHittable })
        XCTAssertTrue(scrollUntilExists(element(app, startingWith: "Health access requested"), in: app), dump(app))

        // First sync: the seeded readings go up.
        tapSyncNow(app)
        XCTAssertTrue(scrollUntilExists(element(app, startingWith: "Lines uploaded"), in: app), dump(app))
        XCTAssertFalse(app.staticTexts["Nothing new since the last sync."].exists, dump(app))

        // Second sync: the anchors hold, nothing is sent again.
        tapSyncNow(app)
        XCTAssertTrue(scrollUntilExists(app.staticTexts["Nothing new since the last sync."], in: app), dump(app))
    }

    /// The app asks for read access to every type the SDK supports, as an app that passes
    /// `HealthKitSync.allSupportedTypes` does. HealthKit raises an exception for a type or a
    /// combination it refuses, which ends the app: the sheet must appear and the app must stay
    /// up. Needs no server. test/e2e/apps.sh runs it with the other tests, as it runs the whole scheme.
    func testAuthorizingEveryTypeShowsTheSheet() throws {
        let app = XCUIApplication()
        app.launchEnvironment["OHS_UITEST_REQUEST_ALL_TYPES"] = "1"
        app.launch()

        // On a simulator where someone answered the sheet before, every type is decided and
        // iOS shows none. HealthKit then knows the whole list, which is what this test is
        // about, so the app's notice of it passes too.
        waitForHealthSheet(app, orNotice: "Every supported type was decided before.")

        // A refused type raises its exception a moment after the request: give it time.
        Thread.sleep(forTimeInterval: 3)
        XCTAssertNotEqual(app.state, .notRunning, "the app ended after the request")
    }

    /// An app that asked for the types of before the biomarkers and then syncs every type the
    /// SDK supports, as an update of the package makes it do: the sync ends, and only the types
    /// never asked for are skipped. Needs no server. It assumes that nobody ever allowed or
    /// declined the new types for this app on this simulator: the other tests never do.
    func testSyncingMoreTypesThanAsked() throws {
        let app = XCUIApplication()
        app.launchEnvironment["OHS_UITEST_SYNC_MORE_TYPES"] = "1"
        app.launch()

        // A second run finds the old types decided: no sheet, the sync runs at once.
        let ended = notice(app, startingWith: "Sync ended")
        if waitForHealthSheet(app, orNotice: "Sync ended") {
            tapTurnOnAllInHealthSheet(app)
            allowInHealthSheet(app, until: { ended.exists })
        }
        if #available(iOS 27.0, *) {
            XCTAssertEqual(ended.label, "Sync ended: 37 types skipped.")
        } else {
            // An older iOS does not have all of the new types.
            XCTAssertNotEqual(ended.label, "Sync ended: 0 types skipped.")
        }
    }

    /// Waits until the Health sheet is on screen (true) or the app shows a notice that starts
    /// with `prefix` (false). Fails when neither comes or the app ends.
    @discardableResult
    private func waitForHealthSheet(_ app: XCUIApplication, orNotice prefix: String) -> Bool {
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let sheet = NSCompoundPredicate(orPredicateWithSubpredicates: [
            turnOnAll, NSPredicate(format: "identifier == %@", "UIA.Health.AuthSheet.DoneButton"),
        ])
        let deadline = Date().addingTimeInterval(sheetTimeout)
        while Date() < deadline {
            XCTAssertNotEqual(app.state, .notRunning, "the app ended while asking for the types")
            for root in [app, springboard] where root.descendants(matching: .any).matching(sheet).firstMatch.exists {
                return true
            }
            if notice(app, startingWith: prefix).exists {
                return false
            }
            Thread.sleep(forTimeInterval: 0.5)
        }
        XCTFail("no Health permission sheet\n" + dump(app))
        return false
    }

    /// The notice the app keeps at the bottom of the screen during a UI test request.
    private func notice(_ app: XCUIApplication, startingWith prefix: String) -> XCUIElement {
        return app.staticTexts.matching(identifier: "uiTestNotice")
            .matching(NSPredicate(format: "label BEGINSWITH %@", prefix)).firstMatch
    }

    /// Taps the button that turns every type on. The Health sheet is a system view shown over
    /// the app; look for the control in the app and in SpringBoard, since the host process
    /// differs between iOS versions.
    /// With `retapping`, taps that button again when the sheet has not shown after a while and
    /// the button is enabled again, that is when the first tap started nothing.
    private func tapTurnOnAllInHealthSheet(_ app: XCUIApplication, retapping button: XCUIElement? = nil) {
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let deadline = Date().addingTimeInterval(sheetTimeout)
        var retapAt = button == nil ? Date.distantFuture : Date().addingTimeInterval(15)
        while Date() < deadline {
            if Date() >= retapAt, let button, button.exists, button.isHittable, button.isEnabled {
                button.tap()
                retapAt = .distantFuture
            }
            for root in [app, springboard] {
                let control = root.descendants(matching: .any).matching(turnOnAll).firstMatch
                if control.exists && control.isHittable {
                    control.tap()
                    return
                }
            }
            Thread.sleep(forTimeInterval: 0.5)
        }
        XCTFail("no button that turns every type on in the Health sheet\n" + dump(app))
    }

    /// Answers the Health sheet, and any system screen after it, until `finished`: taps "Allow",
    /// or on iOS 27 "Continue", which stands at the end of the sheet above "Don't Allow". Allow
    /// stays disabled until a type is turned on, and a tap that turns every type on made while
    /// the sheet is still settling can be lost (seen on CI runners), so that button is tapped
    /// again while Allow stays disabled.
    private func allowInHealthSheet(_ app: XCUIApplication, until finished: () -> Bool) {
        let roots = [app, XCUIApplication(bundleIdentifier: "com.apple.springboard")]
        let allow = NSPredicate(format: "identifier == %@ OR label == %@", "UIA.Health.AuthSheet.DoneButton", "Allow")
        // A text with this label, perhaps inside a button without one.
        let proceed = NSPredicate(format: "label == %@", "Continue")
        let sheet = NSPredicate(format: "label IN %@", ["Health Access", "Don't Allow", "Don\u{2019}t Allow"])
        // iOS 27 then asks how much history to share and keeps Allow disabled until one is chosen.
        let history = NSPredicate(format: "label BEGINSWITH %@", "All Recorded Data")
        var historyChosen = false
        let deadline = Date().addingTimeInterval(sheetTimeout)
        var retryAt = Date().addingTimeInterval(3)
        var retapped = false
        while Date() < deadline {
            if finished() {
                return
            }
            if !historyChosen, let all = roots.map({ $0.descendants(matching: .any).matching(history).firstMatch })
                .first(where: { $0.exists && $0.isHittable }) {
                all.tap()
                historyChosen = true
            }
            let answers = roots
                .flatMap { [$0.buttons.matching(allow).firstMatch, $0.descendants(matching: .any).matching(proceed).firstMatch] }
                .filter { $0.exists && $0.isHittable }
            if let answer = answers.first(where: { $0.isEnabled }) {
                answer.tap()
                retryAt = Date().addingTimeInterval(3)
            } else if Date() >= retryAt {
                let all = roots.map { $0.descendants(matching: .any).matching(turnOnAll).firstMatch }
                    .first { $0.exists && $0.isHittable }
                // With no answer in sight, only the button's label tells whether the tap was lost.
                if let all, !answers.isEmpty
                    || (!retapped && ["Turn On All", "Select All"].contains { all.label.hasPrefix($0) }) {
                    all.tap()
                    retapped = true
                    retryAt = Date().addingTimeInterval(3)
                } else if answers.isEmpty,
                          roots.contains(where: { $0.descendants(matching: .any).matching(sheet).firstMatch.exists }) {
                    app.swipeUp(velocity: .fast)
                }
            }
            Thread.sleep(forTimeInterval: 0.5)
        }
        XCTFail("the Health sheet is not answered\n" + dump(app))
    }

    /// The list is lazy: rows off screen are not in the accessibility tree until shown. Swipes
    /// between checks (toward the end of the list, or back toward its top) until `element` is
    /// on screen or the timeout passes.
    private func scrollUntilExists(_ element: XCUIElement, in app: XCUIApplication, towardTop: Bool = false) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if element.waitForExistence(timeout: 2) && element.isHittable {
                return true
            }
            let list = app.collectionViews.firstMatch
            if towardTop {
                list.swipeDown()
            } else {
                list.swipeUp()
            }
        }
        return element.exists
    }

    private func tapSyncNow(_ app: XCUIApplication) {
        let sync = app.buttons["Sync now"]
        XCTAssertTrue(scrollUntilExists(sync, in: app, towardTop: true), dump(app))
        sync.tap()
    }

    /// The first element whose label starts with `prefix`: a SwiftUI row such as LabeledContent
    /// reads as its title followed by its value.
    private func element(_ app: XCUIApplication, startingWith prefix: String) -> XCUIElement {
        return app.descendants(matching: .any).matching(NSPredicate(format: "label BEGINSWITH %@", prefix)).firstMatch
    }

    private func waitUntilGone(_ element: XCUIElement, _ app: XCUIApplication) {
        let gone = XCTNSPredicateExpectation(predicate: NSPredicate(format: "exists == false"), object: element)
        if XCTWaiter.wait(for: [gone], timeout: timeout) != .completed {
            XCTFail("still on screen: \(element)\n" + dump(app))
        }
    }

    /// The accessibility tree, for a failure message. The token field is a secure field: its
    /// value never appears.
    private func dump(_ app: XCUIApplication) -> String {
        return app.debugDescription
    }
}
