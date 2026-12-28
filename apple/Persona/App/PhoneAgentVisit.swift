#if os(iOS)
import Foundation
import Observation
import PersonaWire

/// The Agents root of the iPhone trial. A list visit is not a write to the regular layout's
/// dev.openChat, and an Agent opened on a task's stack is not a choice on this root.
@MainActor @Observable final class PhoneAgentVisit {
    typealias Scope = PhoneChatResume.Scope

    nonisolated struct Place: Equatable, Sendable {
        let key: SessionKey
        let space: String
        let workspace: String

        init(_ session: Session) {
            key = session.key
            space = session.spaceID ?? ""
            workspace = session.workspaceID ?? ""
        }

        init?(saved: [String]?, group: String) {
            guard let saved, saved.count == 3, let key = SessionKey(path: saved[0]),
                  key.group == group, !key.isPane else { return nil }
            self.key = key
            space = saved[1]
            workspace = saved[2]
        }

        var saved: [String] { [key.path, space, workspace] }
    }

    private let defaults: UserDefaults
    @ObservationIgnored private(set) var scope: Scope?
    @ObservationIgnored private(set) var saved: Place?
    @ObservationIgnored private var restoring = false
    // The detail fetch may be shared. Invalidate only this intent, never the reader owned by AppModel.
    @ObservationIgnored private(set) var pending: Int?
    private(set) var selected: SessionKey?

    init(defaults: UserDefaults) { self.defaults = defaults }

    func bind(_ owner: Scope?) {
        guard owner != scope else { return }
        showList()
        scope = owner
        saved = owner.flatMap { Place(saved: defaults.stringArray(forKey: $0.agentKey), group: $0.group) }
    }

    func cancelRestore() {
        pending = nil
    }

    func showList() {
        cancelRestore()
        selected = nil
        restoring = false
    }

    private func accepts(_ row: Session, in model: AppModel) -> Bool {
        guard let scope, row.group == scope.group, !row.assistant, !row.inSpace, !row.unlisted,
              !row.key.isPane, row.deleted != true, row.archived != true, row.hiddenInAgents != true,
              row.hiddenByDirectory != true, !model.isDeletedConversation(row.key),
              model.assistantScope.has(row.manager, group: row.group) else { return false }
        return model.sideParent(of: row.key) == nil && model.localChildHome(row.key) == nil
    }

    /// Only a visit to Agents may resume. Do not subscribe to a missing row or mark it read just
    /// because it was in a preference. An exact lookup can find a row outside the current page.
    func enter(in model: AppModel, lookup: ((SessionKey) -> Void)? = nil) {
        guard model.usesPhoneChats, let owner = model.phoneChatScope, model.openChat == nil,
              model.openPersonalAgent == nil else { return }
        if owner != model.phoneChats.scope { model.phoneChats.resume(owner, in: model) }
        bind(owner)
        cancelRestore()
        guard let place = saved else { showList(); return }
        if model.latest(place.key) != nil {
            restore(place, in: model)
            return
        }
        showList()
        guard !model.isDeletedConversation(place.key) else { forget(place.key); return }
        pending = model.agentsNavigationRevision
        // A second request may join an in-flight read and return before the row. Reconciliation
        // runs on publication, not on return from this call. No polling or cancellation of shared IO.
        if let lookup { lookup(place.key); return }
        Task { [weak self, weak model] in
            guard let self, let model, self.pending != nil, self.saved == place, self.scope == owner else { return }
            await model.refreshSessionDetail(place.key)
        }
    }

    private func restore(_ place: Place, in model: AppModel) {
        guard let row = model.latest(place.key) else { return } // A transport failure is not deletion.
        guard accepts(row, in: model), Place(row) == place else {
            forget(place.key)
            return
        }
        restoring = true
        selected = place.key
    }

    /// Explicit opens never wait for a list refresh. Do not adopt another assistant's deep link
    /// as this assistant's last Agent, or persist a key until a row establishes ownership.
    func open(_ key: SessionKey, in model: AppModel) {
        guard model.usesPhoneChats else { return }
        bind(model.phoneChatScope)
        cancelRestore()
        restoring = false
        selected = key
        reconcile(in: model)
    }

    func reconcile(in model: AppModel) {
        if let pending, let saved {
            guard pending == model.agentsNavigationRevision, model.selectedTabNow == .chats,
                  model.tabRouter?.isCoveringTab != true, model.openChat == nil, model.openPersonalAgent == nil,
                  model.usesPhoneChats, model.phoneChatScope == scope else { cancelRestore(); return }
            guard model.latest(saved.key) != nil else { return }
            cancelRestore()
            restore(saved, in: model)
            return
        }
        guard let key = selected, let scope, let row = model.latest(key), scope == model.phoneChats.scope else { return }
        let place = Place(row)
        guard accepts(row, in: model), !restoring || place == saved else {
            if restoring { forget(key) }
            return
        }
        guard saved != place else { return }
        saved = place
        defaults.set(place.saved, forKey: scope.agentKey)
    }

    func invalidateRestoration(of key: SessionKey) {
        guard key == saved?.key else { return }
        if restoring || pending != nil { forget(key) }
    }

    func forget(_ key: SessionKey) {
        if key == saved?.key, let scope {
            cancelRestore()
            saved = nil
            defaults.removeObject(forKey: scope.agentKey)
        }
        if selected == key { showList() }
    }
}

extension PhoneChatResume.Scope {
    var agentKey: String { "phoneChats.agent." + suffix }
}
#endif
