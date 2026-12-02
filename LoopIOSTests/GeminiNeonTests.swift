import XCTest
@testable import Loop

final class GeminiNeonTests: XCTestCase {
    func testGeminiToolSignatureSurvivesStreamAndIsOnlyReturnedToGoogle() throws {
        let session = URLSession.shared
        let task = session.dataTask(with: try XCTUnwrap(URL(string: "https://example.invalid")))
        var response: Result<SSEStreamReader.Result, Error>?
        let reader = SSEStreamReader(metrics: InferenceMetrics(provider: "Google Gemini",
                                                               model: "gemini-4-neon",
                                                               toolCount: 1)) { response = $0 }
        let chunk = #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call1","function":{"name":"lookup","arguments":"{}"},"extra_content":{"google":{"thought_signature":"opaque"}}}]}}]}"#
        reader.urlSession(session, dataTask: task, didReceive: Data((chunk + "\n").utf8))
        reader.urlSession(session, task: task, didCompleteWithError: nil)

        let calls = try XCTUnwrap(response).get().toolCalls
        let messages = [
            MessageStruct(role: "assistant", content: "", functions: calls),
            MessageStruct(role: "function", content: "ok", name: "lookup", callId: "call1"),
        ]
        for includeSignature in [true, false] {
            let wire = OpenAIChat.wireMessages(from: messages, includeGeminiSignatures: includeSignature)
            let call = try XCTUnwrap((wire.first?["tool_calls"] as? [[String: Any]])?.first)
            let extra = call["extra_content"] as? [String: [String: String]]
            XCTAssertEqual(extra?["google"]?["thought_signature"], includeSignature ? "opaque" : nil)
            XCTAssertEqual(wire.last?["tool_call_id"] as? String, "call1")
        }
    }
}
