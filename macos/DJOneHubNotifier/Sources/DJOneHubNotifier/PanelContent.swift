import Foundation

enum PanelContent: Equatable {
    case idle
    case incoming(number: String, startedAt: Date)
    case sms(sender: String, preview: String, code: String?)
    case missed(number: String, startedAt: Date)
    case error(message: String)

    var isCall: Bool {
        if case .incoming = self {
            return true
        }
        return false
    }

    var isError: Bool {
        if case .error = self {
            return true
        }
        return false
    }
}

struct OfflineRecoveryPolicy {
    /// 持续超时达到该时长才静默重启一次，避免高 CPU 下误杀仍在运行的后端。
    var timeoutRestartThreshold: TimeInterval = 90
    /// 非超时离线（如连接拒绝）达到该次数后先静默尝试拉起/重启。
    var offlineRestartFailures: Int = 5
    /// 非超时离线持续超过该时长（给重启留出宽限期）仍未恢复才弹提示。
    var offlineBannerThreshold: TimeInterval = 25
    /// 重启冷却时间，避免反复强杀重启形成雪崩。
    var restartCooldown: TimeInterval = 300
    /// 离线提示弹窗冷却时间，避免反复打扰用户。
    var bannerCooldown: TimeInterval = 600
}

struct OfflineRecoveryAction: Equatable {
    var shouldEnsureServices: Bool = false
    var shouldRestartServices: Bool = false
    var shouldShowBanner: Bool = false
}

struct OfflineMonitor {
    let policy: OfflineRecoveryPolicy
    private(set) var consecutiveFailures = 0
    private(set) var consecutiveTimeouts = 0
    private var firstFailureAt: Date?
    private var firstNonTimeoutFailureAt: Date?
    private var lastRestartAt: Date?
    private var lastBannerAt: Date?

    init(policy: OfflineRecoveryPolicy = OfflineRecoveryPolicy()) {
        self.policy = policy
    }

    static func isTimeoutError(_ error: Error) -> Bool {
        if let urlError = error as? URLError, urlError.code == .timedOut {
            return true
        }
        let nsError = error as NSError
        return nsError.domain == NSURLErrorDomain && nsError.code == NSURLErrorTimedOut
    }

    mutating func recordSuccess() {
        consecutiveFailures = 0
        consecutiveTimeouts = 0
        firstFailureAt = nil
        firstNonTimeoutFailureAt = nil
    }

    mutating func noteServiceRestarted(at now: Date = Date()) {
        consecutiveFailures = 0
        consecutiveTimeouts = 0
        firstFailureAt = nil
        firstNonTimeoutFailureAt = nil
        lastRestartAt = now
    }

    mutating func recordFailure(isTimeout: Bool, at now: Date = Date()) -> OfflineRecoveryAction {
        consecutiveFailures += 1
        if firstFailureAt == nil {
            firstFailureAt = now
        }

        let canRestart = lastRestartAt.map { now.timeIntervalSince($0) >= policy.restartCooldown } ?? true
        let canShowBanner = lastBannerAt.map { now.timeIntervalSince($0) >= policy.bannerCooldown } ?? true

        if isTimeout {
            // 请求超时通常源自本机 CPU 占用高或后端繁忙：绝不弹“DJOneHub 暂时离线”浮层，
            // 仅在持续长时间完全无响应时静默检查/自愈。
            consecutiveTimeouts += 1
            firstNonTimeoutFailureAt = nil
            let elapsed = now.timeIntervalSince(firstFailureAt ?? now)
            if elapsed >= policy.timeoutRestartThreshold && canRestart {
                lastRestartAt = now
                return OfflineRecoveryAction(
                    shouldEnsureServices: true,
                    shouldRestartServices: true,
                    shouldShowBanner: false
                )
            }
            return OfflineRecoveryAction()
        }

        // 非超时错误（例如 Connection refused）：服务可能真的退出或尚未监听。
        consecutiveTimeouts = 0
        if firstNonTimeoutFailureAt == nil {
            firstNonTimeoutFailureAt = now
        }
        var action = OfflineRecoveryAction()
        if consecutiveFailures >= policy.offlineRestartFailures && canRestart {
            lastRestartAt = now
            action.shouldEnsureServices = true
            action.shouldRestartServices = true
        }
        let nonTimeoutElapsed = now.timeIntervalSince(firstNonTimeoutFailureAt ?? now)
        if nonTimeoutElapsed >= policy.offlineBannerThreshold && canShowBanner {
            lastBannerAt = now
            action.shouldShowBanner = true
        }
        return action
    }
}

enum NotificationText {
    static func displayNumber(_ number: String?) -> String {
        let trimmed = number?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return trimmed.isEmpty ? "未知号码" : trimmed
    }

    static func smsPreview(_ message: SMSMessage, limit: Int = 48) -> String {
        if let code = message.code, !code.isEmpty {
            return "验证码 \(code)"
        }
        let singleLine = message.content
            .replacingOccurrences(of: "\r", with: " ")
            .replacingOccurrences(of: "\n", with: " ")
            .trimmingCharacters(in: .whitespacesAndNewlines)
        guard singleLine.count > limit else {
            return singleLine
        }
        return String(singleLine.prefix(limit)) + "…"
    }
}
