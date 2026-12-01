//
//  LoopRunnerPollerTests.swift
//  LoopIOSTests
//
//  Unit tests for LoopRunnerPoller. Verifies since-cursor advancement,
//  notification deduplication, and runner-notification classification.
//

import XCTest
@testable import Loop

final class LoopRunnerPollerTests: XCTestCase {

    private let testRunnerId = "test-runner-\(UUID().uuidString)"

    override func tearDown() {
        LoopRunnerPoller.shared.clearState(for: testRunnerId)
        super.tearDown()
    }

    // MARK: - Opaque cursor

    func testLastSinceDefaultsToNil() {
        XCTAssertNil(LoopRunnerPoller.shared.lastSince(for: testRunnerId, kind: "turns"))
    }

    func testSetAndReadCursorVerbatim() {
        let token = "1764600000123456789"
        LoopRunnerPoller.shared.setLastSince(token, for: testRunnerId, kind: "turns")
        XCTAssertEqual(LoopRunnerPoller.shared.lastSince(for: testRunnerId, kind: "turns"), token)
    }

    func testTurnsAndJobsCursorsAreIndependent() {
        let turnsToken = "1764600000000000001"
        let jobsToken = "1764600000000000002"
        let poller = LoopRunnerPoller.shared

        poller.setLastSince(turnsToken, for: testRunnerId, kind: "turns")
        poller.setLastSince(jobsToken, for: testRunnerId, kind: "jobs")

        XCTAssertEqual(poller.lastSince(for: testRunnerId, kind: "turns"), turnsToken)
        XCTAssertEqual(poller.lastSince(for: testRunnerId, kind: "jobs"), jobsToken)
    }

    func testClearStateRemovesCursors() {
        let poller = LoopRunnerPoller.shared
        poller.setLastSince("123", for: testRunnerId, kind: "turns")
        poller.setLastSince("456", for: testRunnerId, kind: "jobs")

        poller.clearState(for: testRunnerId)

        XCTAssertNil(poller.lastSince(for: testRunnerId, kind: "turns"))
        XCTAssertNil(poller.lastSince(for: testRunnerId, kind: "jobs"))
    }

    /// A cursor written by older builds was a `Double` Unix-seconds value. It
    /// must be converted in place to the numeric token and then never touched
    /// again, so subsequent polls send the runner's exact value back.
    func testMigratesLegacyDoubleCursorToNumericToken() {
        let key = "loop.runner.\(testRunnerId).turns.since"
        let defaults = UserDefaults.standard
        defaults.removeObject(forKey: key)
        defaults.set(1_764_600_000.1234567, forKey: key)

        let token = LoopRunnerPoller.shared.lastSince(for: testRunnerId, kind: "turns")
        XCTAssertNotNil(token)
        XCTAssertTrue(RunnerCursor.isNumeric(token!))
        XCTAssertEqual(defaults.string(forKey: key), token)
        XCTAssertEqual(LoopRunnerPoller.shared.lastSince(for: testRunnerId, kind: "turns"), token)
    }

    // MARK: - Notification classification

    func testIsRunnerNotificationForTurn() {
        let userInfo: [AnyHashable: Any] = [
            "type": "runner_turn",
            "runner_id": "r1",
            "turn_id": "t1",
        ]
        XCTAssertTrue(LoopRunnerPoller.isRunnerNotification(userInfo))
    }

    func testIsRunnerNotificationForJob() {
        let userInfo: [AnyHashable: Any] = [
            "type": "runner_job",
            "runner_id": "r1",
            "job_id": "j1",
            "turn_id": "t1",
        ]
        XCTAssertTrue(LoopRunnerPoller.isRunnerNotification(userInfo))
    }

    func testIsNotRunnerNotificationForScheduler() {
        let userInfo: [AnyHashable: Any] = [
            "type": "scheduler",
            "job_id": "j1",
        ]
        XCTAssertFalse(LoopRunnerPoller.isRunnerNotification(userInfo))
    }

    func testIsNotRunnerNotificationForEmpty() {
        XCTAssertFalse(LoopRunnerPoller.isRunnerNotification([:]))
    }

    // MARK: - UserInfo extraction

    func testTurnIdExtraction() {
        let userInfo: [AnyHashable: Any] = ["turn_id": "t-42"]
        XCTAssertEqual(LoopRunnerPoller.turnId(from: userInfo), "t-42")
    }

    func testRunnerIdExtraction() {
        let userInfo: [AnyHashable: Any] = ["runner_id": "r-7"]
        XCTAssertEqual(LoopRunnerPoller.runnerId(from: userInfo), "r-7")
    }

    func testMissingKeysReturnNil() {
        XCTAssertNil(LoopRunnerPoller.turnId(from: [:]))
        XCTAssertNil(LoopRunnerPoller.runnerId(from: [:]))
    }

    // MARK: - RunnerConfig model

    func testRunnerConfigGeneratesSecretRef() {
        let config = RunnerConfig(nickname: "Test", baseURL: "https://example.com")
        XCTAssertTrue(config.secretRef.hasPrefix("com.loop.runner.secret."))
        XCTAssertEqual(config.lastSeenTurnCount, 0)
    }

    func testRunnerConfigEquality() {
        let a = RunnerConfig(id: "x", nickname: "A", baseURL: "https://a.com")
        var b = RunnerConfig(id: "x", nickname: "A", baseURL: "https://a.com")
        b.lastSeenTurnCount = 5
        // Different lastSeenTurnCount → not equal
        XCTAssertNotEqual(a, b)
    }
}
