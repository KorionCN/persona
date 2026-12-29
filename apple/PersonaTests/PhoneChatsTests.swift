import Foundation
import PersonaWire
import SwiftUI
import Testing
@testable import Persona

@MainActor @Suite(.serialized) struct PhoneChatsTests {
    private func session(_ id: String, manager: String = "assistant", archived: Bool = false) throws -> Session {
        let source = #"{"machine_id":"box","session_id":"\#(id)","title":"\#(id)","manager":"\#(manager)","status":"idle","assistant":true,"archived":\#(archived)}"#
        return try JSON.decoder.decode(Session.self, from: Data(source.utf8))
    }

    private func withPhone(_ body: (AppModel, UserDefaults) throws -> Void) throws {
        let name = "test-phone-" + UUID().uuidString
        let defaults = try #require(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        try body(makePhone(name: name, defaults: defaults), defaults)
    }

    private func makePhone(name: String, defaults: UserDefaults) throws -> AppModel {
        let folder = FileManager.default.temporaryDirectory.appending(path: name)
        let registry = HubRegistry(hubs: [PairedHub(id: "first", config: ServerConfig(url: URL(string: "https://example.com")!, token: "sample"))])
        let model = AppModel(stateFolder: folder, readHubRegistry: { .registry(registry) }, hubSelectionDefaults: defaults,
                             homeDefaults: defaults)
        var state = APIClient.AssistantState(machineID: "box", launcher: "sample", cwd: "/example", conversations: [])
        state.main = "main"
        let managerData = #"{"default":"assistant","managers":[{"id":"assistant","name":"One","online":true,"default":true},{"id":"second","name":"Two","online":true}]}"#
        model.managerRosters[""] = ManagerRoster(try JSON.decoder.decode(APIClient.ManagerList.self, from: Data(managerData.utf8)))
        model.assistantSettingsSaved(state)
        model.applySessions([MachineRef(group: "", id: "box"): [try session("main"), try session("ordinary"),
                                                                try session("another", manager: "second")]])
        let scope = try #require(model.phoneChatScope)
        model.phoneChats.setEnabled(true)
        model.phoneChats.resume(scope, in: model)
        return model
    }

    @Test func inheritedOrderAllowsFourAndPreservesUnavailableSlots() {
        let original = ["inbox", "absent", "kb", "routines", "future"]
        var list = PhoneBarOrder(original, available: ["inbox", "kb", "agents", "routines", "home"], messages: false)
        #expect(list.visible == ["inbox", "kb", "routines"])
        #expect({ list.place("agents", at: 1) }())
        #expect(list.all == ["inbox", "absent", "agents", "kb", "future", "routines"])
        #expect(!{ list.place("home", at: 1) }())
        #expect(!{ list.place("absent", at: 1) }())
        #expect({ list.place("routines", at: 0) }())
        #expect(list.visible == ["routines", "inbox", "agents", "kb"])
        #expect({ list.place("agents", at: nil) }())
        #expect(list.visible == ["routines", "inbox", "kb"])
        #expect(list.all.filter { !list.available.contains($0) } == ["absent", "future"])
        #expect(PhoneBarOrder([], available: list.available, messages: false).visible.isEmpty)
    }

    @Test func fixedEndsAndMessagesRespectTheSeparatePlacement() {
        var bar = PhoneBarOrder(["assistant", "more", "inbox", "inbox", "kb", "routines", "home"],
                                available: ["messages", "inbox", "agents", "kb", "routines", "home"], messages: true)
        #expect(bar.visible == ["messages", "inbox", "kb", "routines"])
        #expect(!{ bar.place("messages", at: nil) }())
        #expect(!{ bar.place("more", at: 0) }())
        #expect(!{ bar.place("assistant", at: nil) }())
        #expect({ bar.place("kb", at: nil) }())
        #expect(bar.visible == ["messages", "inbox", "routines", "home"])
        let withoutMessages = PhoneBarOrder(bar.all, available: bar.available.subtracting(["messages"]), messages: false)
        #expect(withoutMessages.visible == ["inbox", "routines", "home"])
    }

    @Test func gridAndStripHaveDistinctDropRegions() {
        for width: CGFloat in [320, 375, 402, 440] {
            let strip = CGRect(x: 0, y: 580, width: width, height: 54)
            func slot(_ x: CGFloat, y: CGFloat = 600, rtl: Bool = false) -> Int? {
                PhoneBarOrder.slot(at: .init(x: x, y: y), strip: strip, others: 3, rtl: rtl)
            }
            #expect(slot(0) == 0 && slot(width) == 3)
            #expect(slot(width, rtl: true) == 0 && slot(0, rtl: true) == 3)
            #expect(slot(width / 2, y: 340) == nil)
            #expect(slot(width / 2, y: strip.minY - 8) != nil)
        }
    }

    @Test func historyDoesNotPromoteAPinToAnotherKindOfChat() throws {
        let rows = try [session("main"), session("b"), session("a"), session("c"), session("closed", archived: true), session("background")]
        let list = AssistantSidebarGroups.history(rows, main: rows[0].key, pins: ["main", "a", "a", "closed"],
                                                  background: "background", order: ["c", "a", "b"], tasks: .none, includeTasks: false)
        #expect(list.pinned.map(\.sessionID) == ["a"])
        #expect(list.recent.map(\.sessionID) == ["c", "b"])
        #expect(AssistantSidebarSearch.filter(list.pinned + list.recent, "B").map(\.sessionID) == ["b"])
    }

    @Test func mainFirstThenSelectionAndDraftSurviveReturnAndAnIncompleteList() throws {
        try withPhone { model, defaults in
            let scope = try #require(model.phoneChatScope)
            let other = try session("ordinary").key
            #expect(model.assistantCurrent == model.assistantMain)
            #expect(model.assistantMain?.sessionID == "main")
            model.openAssistantConversation(other)
            model.setDraft("Not sent", for: other)
            #expect(defaults.string(forKey: scope.choiceKey) == other.path)
            model.phoneChats.setEnabled(false)
            model.applySessions([other.machineRef: []], complete: false)
            model.phoneChats.setEnabled(true)
            model.phoneChats.resume(scope, in: model)
            #expect(model.assistantCurrent == other)
            #expect(model.drafts[other] == "Not sent")
            model.openAssistantConversation(try #require(model.assistantMain))
            model.phoneChats.fallBack(from: other, in: model)
            #expect(model.assistantCurrent == model.assistantMain)
            #expect(defaults.object(forKey: scope.choiceKey) == nil)
        }
    }

    @Test func newChatAndTargetedOpensBeatStaleRestoration() throws {
        try withPhone { model, defaults in
            let scope = try #require(model.phoneChatScope)
            let other = try session("ordinary").key
            model.openAssistantConversation(other)
            model.phoneChats.setEnabled(false)
            model.phoneChats.setEnabled(true)
            model.phoneChats.resume(scope, in: model)
            model.openAssistantConversation(other)
            model.phoneChats.fallBack(from: other, in: model)
            #expect(model.assistantCurrent == other, "even reopening the same row cancels the older lookup")
            model.openAssistantConversation(try session("another").key, manager: "second")
            #expect(model.assistantCurrent?.sessionID == "another")
            #expect(defaults.string(forKey: scope.choiceKey) == other.path)
            model.noteNewAssistantChat()
            model.assistantCurrent = nil
            model.selectAssistantMain(after: model.assistantNewChat)
            #expect(model.assistantCurrent == nil)
            #expect(defaults.string(forKey: scope.choiceKey) == "")
        }
    }

    @Test func archivedRestoreFallsBackAndOtherAccountsCannotReadTheChoice() throws {
        try withPhone { model, defaults in
            let scope = try #require(model.phoneChatScope)
            let chat = try session("ordinary")
            model.openAssistantConversation(chat.key)
            model.phoneChats.saveBar(["agents"], for: scope)
            let second = PhoneChatResume.Scope(group: "", account: scope.account, assistant: "second")
            let replaced = PhoneChatResume.Scope(group: "", account: "replacement", assistant: scope.assistant)
            for new in [second, replaced] {
                #expect(defaults.object(forKey: new.choiceKey) == nil)
                model.phoneChats.resume(new, in: model)
                #expect(model.assistantCurrent != chat.key)
                #expect(model.phoneChats.bar == nil)
                model.phoneChats.saveBar(["kb"], for: scope)
                #expect(model.phoneChats.bar == nil)
            }
            model.phoneChats.resume(scope, in: model)
            #expect(model.assistantCurrent == chat.key && model.phoneChats.bar == ["agents"])
            model.applySessions([chat.key.machineRef: [try session("ordinary", archived: true)]])
            #expect(model.assistantCurrent == model.assistantMain)
            #expect(defaults.object(forKey: scope.choiceKey) == nil)
        }
    }

    @Test func switchingOffRestoresTheSavedPlaceWithoutRewritingIt() throws {
        try withPhone { model, defaults in
            let scope = try #require(model.phoneChatScope)
            let original = try session("ordinary").key
            defaults.set("sidebar", forKey: "app.navigation")
            defaults.set(["kb", "other-device"], forKey: "shell.tabs.pins")
            defaults.set(AppTab.chats.rawValue, forKey: "app.tab")
            defaults.set(original.path, forKey: "assistant.current")
            model.phoneChats.saveBar(["agents"], for: scope)
            model.setPhoneChats(false)
            #expect(!model.usesPhoneChats)
            #expect(model.selectedTab == .chats)
            #expect(model.assistantCurrent == original)
            model.setPhoneChats(true)
            #expect(model.selectedTab == .assistant)
            #expect(model.assistantCurrent == model.assistantMain)
            #expect(model.phoneChats.bar == ["agents"])
            #expect(defaults.string(forKey: "app.navigation") == "sidebar")
            #expect(defaults.stringArray(forKey: "shell.tabs.pins") == ["kb", "other-device"])
            #expect(defaults.string(forKey: "app.tab") == AppTab.chats.rawValue)
            #expect(defaults.string(forKey: "assistant.current") == original.path)
        }
    }

    @Test(arguments: [CompactFloatingChromePrefs.enabledByDefault, false])
    func phoneAgentPinsOnlyTheHeaderOnCompactScreens(floating: Bool) {
        let ordinary = CompactFloatingChromeInputs(preferenceEnabled: floating, isCompactWidth: true)
        var root = ordinary
        root.isPhoneAgentRoot = true
        #expect(ordinary.showsFloatingHeader == floating)
        #expect(!root.showsFloatingHeader)
        #expect(root.isEligible == ordinary.isEligible)

        var state = CompactFloatingChromeState()
        #expect(state.isCollapsed(for: root) == floating)
        let start = Date(timeIntervalSinceReferenceDate: 0)
        state.expandManually(now: start)
        let afterGrace = start.addingTimeInterval(CompactFloatingChromeState.expandGraceInterval + 1)
        for protection in [\CompactFloatingChromeInputs.hasDraft, \.hasAttachments, \.hasBlockingFooterContent] {
            var protected = root
            protected[keyPath: protection] = true
            let folded = state.recordDrag(delta: 80, userDragging: true, inputs: protected, now: afterGrace)
            #expect(!folded && !state.isCollapsed(for: protected))
        }
        let folded = state.recordDrag(delta: 80, userDragging: true, inputs: root, now: afterGrace)
        #expect(folded == floating && state.isCollapsed(for: root) == floating)
        root.isFocused = true
        #expect(!state.isCollapsed(for: root))
        root.isFocused = false
        root.isChatPane = false
        #expect(!root.showsFloatingHeader && !state.isCollapsed(for: root))
    }

    @Test func visitingAgentsInTheTrialDoesNotConsumeOrReplaceTheRegularRestoreMarker() throws {
        try withPhone { model, _ in
            let original = AppModel.rememberedChat
            defer { AppModel.rememberedChat = original }
            let prior = SessionKey(machineID: "box", sessionID: "prior")
            let other = SessionKey(machineID: "box", sessionID: "another-agent")
            AppModel.rememberedChat = prior.path
            model.selectHomeTab(.chats)
            #expect(model.agentVisit == nil && model.openChat == nil)
            #expect(AppModel.rememberedChat == prior.path)
            model.open(other)
            #expect(model.openChat == other)
            model.rememberAgentVisit(other)
            #expect(AppModel.rememberedChat == prior.path)
            model.setPhoneChats(false)
            #expect(model.agentVisit == prior.path)
        }
    }

    @Test func agentVisitIsExplicitAndIndependentOfTheAssistantAndRegularLayout() throws {
        try withPhone { model, defaults in
            let scope = try #require(model.phoneChatScope)
            let assistant = model.assistantCurrent
            let original = AppModel.rememberedChat
            var agent = try session("agent")
            agent.assistant = false
            agent.spaceID = "work"
            model.adopt(agent)
            let visit = model.phoneChats.agents
            model.selectHomeTab(.chats)
            #expect(visit.selected == nil)
            visit.open(agent.key, in: model)
            #expect(defaults.stringArray(forKey: scope.agentKey)?.first == agent.key.path)
            #expect(model.assistantCurrent == assistant && defaults.object(forKey: scope.choiceKey) == nil)
            model.setPhoneChats(false)
            #expect(visit.selected == nil && AppModel.rememberedChat == original)
            model.setPhoneChats(true)
            #expect(model.selectedTab == .assistant && visit.selected == nil)
            model.selectHomeTab(.chats)
            #expect(visit.selected == agent.key)
            let other = try session("ordinary").key
            model.openChat = other
            model.selectHomeTab(.chats)
            #expect(model.openChat == other)
            visit.open(other, in: model)
            #expect(visit.saved?.key == agent.key)
            model.openChat = nil
            model.selectHomeTab(.chats)
            agent.spaceID = "moved"
            model.applySessions([agent.machineRef: [agent]])
            #expect(visit.selected == nil && defaults.object(forKey: scope.agentKey) == nil)
        }
    }

    @Test func agentChoiceNeverCrossesOwnersOrReopensAnArchivedSession() throws {
        try withPhone { model, _ in
            let scope = try #require(model.phoneChatScope)
            let visit = model.phoneChats.agents
            var agent = try session("agent")
            agent.assistant = false
            model.adopt(agent)
            visit.open(agent.key, in: model)
            for next in [PhoneChatResume.Scope(group: "other", account: scope.account, assistant: scope.assistant),
                         .init(group: scope.group, account: "replacement", assistant: scope.assistant),
                         .init(group: scope.group, account: scope.account, assistant: "second")] {
                visit.bind(next)
                #expect(visit.selected == nil && visit.saved == nil)
            }
            model.selectHomeTab(.chats)
            #expect(visit.selected == agent.key)
            agent.archived = true
            model.applySessions([agent.machineRef: [agent]])
            #expect(visit.selected == nil && visit.saved == nil)
        }
    }

    @Test func aSlowListCannotPopASelectionButAConfirmedRemovalEndsRestoration() throws {
        try withPhone { model, _ in
            var agent = try session("created")
            agent.assistant = false
            model.adopt(agent)
            let visit = model.phoneChats.agents
            model.selectedTab = .chats
            visit.open(agent.key, in: model)
            model.landCompleteSessionList([], group: "") // a request already out when creation succeeded
            #expect(visit.selected == agent.key)
            model.applySessions([agent.machineRef: [agent]])
            model.selectHomeTab(.chats)
            model.landSessionSummaries([], group: "")
            #expect(visit.selected == agent.key)
            model.landCompleteSessionList([], group: "")
            #expect(visit.selected == nil && visit.saved == nil)
        }
    }

    private func computer(_ id: String, manager: String = "assistant", online: Bool = true) throws -> Machine {
        let data = #"{"id":"\#(id)","name":"\#(id)","kind":"ssh","online":\#(online),"manager":"\#(manager)"}"#
        return try JSON.decoder.decode(Machine.self, from: Data(data.utf8))
    }

    private func permission(on key: SessionKey, manager: String) throws -> Interaction {
        let data = #"{"id":"ask","machine_id":"\#(key.machineID)","session_id":"\#(key.sessionID)","kind":"permission","manager":"\#(manager)"}"#
        var card = try JSON.decoder.decode(Interaction.self, from: Data(data.utf8))
        card.group = key.group
        return card
    }

    @Test func phoneMachineFilterFollowsTheAssistantInPagesCountsAndWaitingCards() async throws {
        let name = "phone-agents-" + UUID().uuidString
        let defaults = try #require(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        defaults.set("first-box", forKey: AgentListSettings.machineKey)
        let model = try makePhone(name: name, defaults: defaults)
        let hub = FakeHub()
        let link = try #require(model.link(""))
        link.transportForTests = try #require(hub.client.transport)
        link.received(HubHello(features: ["sessions_list", SessionListQuery.sessionsManagerFeature]))
        hub.on("GET", "/api/v1/sessions") { req in
            let second = req.query["manager"] == "second"
            let box = second ? "second-box" : "first-box"
            let owner = second ? "second" : "assistant"
            if req.query["counts"] == "1" {
                return Data(#"{"total":1,"machine":{},"project":{},"group":{},"state":{},"revision":"r"}"#.utf8)
            }
            let row = #"{"machine_id":"\#(box)","session_id":"active","manager":"\#(owner)","state":"needs_you"}"#
            let match = req.query["machine_id"].map { $0 == box } ?? true
            return Data(#"{"sessions":[\#(match ? row : "")],"remove":[],"has_more":false,"revision":"r","total":\#(match ? 1 : 0)}"#.utf8)
        }
        model.replaceMachines("", [try computer("first-box"), try computer("second-box", manager: "second")])
        let live = AgentListSettings.Live(phoneGrouping: .recent, phoneSections: true)
        let request = AgentListSettings.Request(live)
        let picker = model.agentListFilters.selection(model, phone: true)
        #expect(picker.wrappedValue == "first-box" && request.resolve(model).selectedHub == "")
        await model.sessionLists.select(request, model: model)
        #expect(hub.sent("GET", "/api/v1/sessions").contains { $0.query["machine_id"] == "first-box" && $0.query["manager"] == "assistant" })

        // No mounted list or SwiftUI task to repair a bad rescope after the fact.
        model.assistantPicks[""] = "second"
        await model.sessionLists.rescope("", model: model)
        let reads = hub.sent("GET", "/api/v1/sessions").filter { $0.query["manager"] == "second" }
        #expect(reads.contains { $0.query["limit"] == "50" } && reads.contains { $0.query["counts"] == "1" })
        #expect(reads.allSatisfy { $0.query["machine_id"] == nil && $0.query["cursor"] == nil })
        #expect(model.sessionLists.hubFilter == nil && model.sessionLists.selected.machine.isEmpty)
        let key = SessionKey(machineID: "second-box", sessionID: "active")
        model.replaceInteractions("", [try permission(on: key, manager: "second")])
        #expect(picker.wrappedValue.isEmpty && request.resolve(model).selectedHub == nil)
        for mode in [DevGrouping.recent, .repo] {
            let settings = AgentListSettings.projection(model, live: .init(phoneGrouping: mode, phoneSections: mode == .recent))
            #expect(settings.machine.isEmpty && settings.listQuery.machine.isEmpty)
            let projection = AgentListProjection.build(.init(sessions: model.sessionLists.sessions, machines: model.scopedMachines(), settings: settings))
            let cards = AgentsNeedsYou.cards(model.scopedInteractions, session: model.cardSessionResolver(), machine: picker.wrappedValue)
            #expect(projection.base.map(\.key) == [key] && cards.map(\.sessionKey) == [key])
            #expect(AgentsNeedsYou.rows(cards: cards, waiting: AgentsNeedsYou.waiting(projection.base)).map(\.key) == [key])
        }
        picker.wrappedValue = "second-box"
        #expect(request.resolve(model).query.machine == "second-box")
        #expect(AgentListSettings.projection(model).machine == "first-box")
        #expect(defaults.string(forKey: AgentListSettings.machineKey) == "first-box")
    }

    @Test func phoneMachineFilterSurvivesLateAndOfflineListsWithoutEditingTheRegularPick() throws {
        try withPhone { model, defaults in
            let filters = model.agentListFilters
            let regular = filters.selection(model, phone: false)
            regular.wrappedValue = "box"
            let phone = filters.selection(model, phone: true)
            let live = AgentListSettings.Live(phoneGrouping: .recent, phoneSections: true)
            let request = AgentListSettings.Request(live)
            let offline = try computer("box", online: false)
            #expect(phone.wrappedValue.isEmpty && request.resolve(model).query.machine.isEmpty)
            model.replaceMachines("", [offline])
            #expect(phone.wrappedValue == "box" && request.resolve(model).query.machine == "box")
            model.replaceMachines("", [try computer("replacement")])
            #expect(phone.wrappedValue.isEmpty && request.resolve(model).selectedHub == nil)
            #expect(AgentListSettings.projection(model, live: live).machine.isEmpty)
            phone.wrappedValue = "replacement"
            model.replaceMachines("", [])
            #expect(phone.wrappedValue.isEmpty)
            model.replaceMachines("", [try computer("replacement", online: false), offline])
            #expect(phone.wrappedValue == "replacement")
            phone.wrappedValue = ""
            #expect(request.resolve(model).machine.isEmpty && regular.wrappedValue == "box")
            model.phoneChats.leave(in: model)
            #expect(AgentListSettings.projection(model).listQuery.machine == "box")
            #expect(defaults.string(forKey: AgentListSettings.machineKey) == "box")
        }
    }

    @Test func phoneMachineSelectionRespectsOtherHubsAndAReplacementPairing() async throws {
        let name = "phone-pairing-" + UUID().uuidString
        let defaults = try #require(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        let model = try makePhone(name: name, defaults: defaults)
        model.registry.hubs.append(PairedHub(id: "elsewhere", config: ServerConfig(url: URL(string: "https://example.org")!, token: "sample"), group: "other"))
        model.buildLinks()
        model.replaceMachines("", [try computer("box")])
        model.replaceMachines("other", [try computer("box", manager: "second")])
        let filters = model.agentListFilters
        let phone = filters.selection(model, phone: true)
        let request = AgentListSettings.Request(.init(phoneGrouping: .recent))
        phone.wrappedValue = "other|box"
        #expect(request.resolve(model).selectedHub == "other" && request.resolve(model).query.machine == "box")
        filters.chooseHub(HubFilter.value(""), phone: true)
        #expect(phone.wrappedValue.isEmpty && request.resolve(model).selectedHub == "")
        #expect(defaults.string(forKey: HubFilter.key) == nil)
        phone.wrappedValue = "box"
        model.registry.hubs[0].id = "replacement"
        model.buildLinks()
        #expect(phone.wrappedValue.isEmpty && request.resolve(model).query.machine.isEmpty)
        model.replaceMachines("", [try computer("box")])
        #expect(phone.wrappedValue.isEmpty, "A reused group and machine ID are not a pairing")
        await model.phoneChats.replacement?.value
    }

    @Test(arguments: [false, true], [false, true])
    func phoneMachineOwnerTracksTheFilteredGroupEvenWhenItIsNotCurrent(inherited: Bool, remove: Bool) throws {
        try withPhone { model, _ in
            let other = PairedHub(id: "other-owner", config: ServerConfig(url: URL(string: "https://example.org")!, token: "sample"), group: "other")
            model.registry.hubs.append(other)
            model.buildLinks()
            let original = try #require(model.phoneChatScope)
            let filters = model.agentListFilters
            let regular = filters.selection(model, phone: false)
            regular.wrappedValue = inherited ? "other|box" : ""
            model.replaceMachines("other", [try computer("box")])
            let phone = filters.selection(model, phone: true)
            if !inherited { phone.wrappedValue = "other|box" }
            let live = AgentListSettings.Live(phoneGrouping: .recent, phoneSections: true)
            let request = AgentListSettings.Request(live)
            #expect(request.resolve(model).selectedHub == "other" && phone.wrappedValue == "other|box")
            model.registry = try #require(DeviceCredentialTrade.registry(model.registry, hub: other.id, old: "sample", token: "device", deviceID: "temporary"))
            model.buildLinks()
            #expect(phone.wrappedValue == "other|box", "A normal device credential upgrade keeps the pairing")
            var replacement = model.registry.hubs[1]
            if remove {
                model.registry.hubs.remove(at: 1)
                model.buildLinks()
                #expect(phone.wrappedValue.isEmpty)
                model.registry.hubs.append(replacement)
            } else {
                replacement.config.token = "new-sample"
                replacement.tradedPairing = nil
                model.registry.hubs[1] = replacement
            }
            model.buildLinks()
            model.replaceMachines("other", [try computer("box"), try computer("second")])
            #expect(model.phoneChatScope == original, "The foreground pairing never changed")
            #expect(phone.wrappedValue.isEmpty && request.resolve(model).selectedHub == nil)
            let second = SessionKey(group: "other", machineID: "second", sessionID: "needs-help")
            model.replaceInteractions("other", [try permission(on: second, manager: "assistant")])
            let settings = AgentListSettings.projection(model, live: live)
            let cards = AgentsNeedsYou.cards(model.scopedInteractions, session: model.cardSessionResolver(), machine: settings.machine, hub: settings.hub)
            #expect(settings.listQuery.machine.isEmpty && cards.map(\.sessionKey) == [second])
            model.phoneChats.leave(in: model)
            #expect(regular.wrappedValue == (inherited ? "other|box" : ""))
            model.phoneChats.setEnabled(true)
            model.phoneChats.resume(model.phoneChatScope, in: model)
            #expect(phone.wrappedValue.isEmpty && request.resolve(model).query.machine.isEmpty)
            phone.wrappedValue = "other|box"
            #expect(request.resolve(model).selectedHub == "other", "The new pairing still allows an explicit pick")
        }
    }

    @Test(arguments: [false, true])
    func phoneMachineInheritanceDoesNotCrossAReplacementWhileOptedOut(remove: Bool) throws {
        try withPhone { model, defaults in
            let other = PairedHub(id: "previous", config: ServerConfig(url: URL(string: "https://example.org")!, token: "sample"), group: "other")
            model.registry.hubs.append(other)
            model.buildLinks()
            model.replaceMachines("other", [try computer("box")])
            let regular = model.agentListFilters.selection(model, phone: false)
            regular.wrappedValue = "other|box"
            let phone = model.agentListFilters.selection(model, phone: true)
            #expect(phone.wrappedValue == "other|box")
            model.phoneChats.leave(in: model)
            #expect(!model.usesPhoneChats && PhoneChatResume(defaults: defaults, phone: true).hasRun)
            if remove {
                model.registry.hubs.remove(at: 1)
                model.buildLinks()
                model.registry.hubs.append(other)
            } else {
                model.registry.hubs[1].id = "replacement"
            }
            model.buildLinks()
            model.replaceMachines("other", [try computer("box"), try computer("second")])
            #expect(regular.wrappedValue == "other|box")
            model.phoneChats.setEnabled(true)
            model.phoneChats.resume(model.phoneChatScope, in: model)
            #expect(phone.wrappedValue.isEmpty && regular.wrappedValue == "other|box")
            #expect(AgentListSettings.Request(.init(phoneGrouping: .recent)).resolve(model).selectedHub == nil)
        }
    }

    @Test func duplicateKeyRequestsDeliverOnlyTheLatestMessageOnce() throws {
        try withPhone { model, _ in
            var agent = try session("target")
            agent.assistant = false
            model.adopt(agent)
            let visit = model.phoneChats.agents
            model.openLinked(agent.key, item: "earlier")
            let first = try #require(model.phoneAgentRequest)
            model.openLinked(agent.key, item: "later")
            let second = try #require(model.phoneAgentRequest)
            #expect(second.serial > first.serial)
            #expect(visit.take(first, in: model) == nil)
            #expect(model.openChat == agent.key && model.messageJump?.item == "later")
            #expect(visit.take(second, in: model) != nil)
            #expect(visit.selected == agent.key && model.openChat == nil && model.messageJump?.item == "later")
            #expect(visit.take(second, in: model) == nil)
            model.openLinked(agent.key, item: "abandoned")
            let third = try #require(model.phoneAgentRequest)
            model.selectedTab = .assistant
            #expect(visit.take(third, in: model) == nil)
            #expect(model.openChat == nil && model.messageJump == nil && model.selectedTab == .assistant)
            model.selectHomeTab(.chats)
            #expect(visit.selected == agent.key)
            model.openLinked(agent.key, item: "obsolete")
            let old = try #require(model.phoneAgentRequest)
            var next = agent
            next.sessionID = "other"
            model.adopt(next)
            model.openLinked(next.key, item: "latest")
            #expect(visit.take(old, in: model) == nil)
            let last = try #require(model.phoneAgentRequest)
            #expect(visit.take(last, in: model) != nil)
            #expect(visit.selected == next.key && model.messageJump?.item == "latest")
        }
    }

    @Test(arguments: [SessionPane.files, .git])
    func sameAgentTargetsWaitForChatAndOnlyTheNewestRequestLands(pane: SessionPane) throws {
        try withPhone { model, _ in
            var row = try session("same-agent")
            row.assistant = false
            row.state = .unread
            model.adopt(row)
            let visit = model.phoneChats.agents
            let key = row.key
            @MainActor func accept() throws {
                let request = try #require(model.phoneAgentRequest)
                #expect(visit.take(request, in: model) != nil)
            }
            model.open(key)
            try accept()
            #expect(visit.takeLanding(for: key, pane: pane, in: model) == nil, "A plain selection or row menu owns its pane")
            model.openLinked(key, item: "old")
            let old = try #require(model.phoneAgentRequest)
            model.open(key, latestAnswer: true)
            let firstNotice = try #require(model.phoneAgentRequest)
            model.open(key, latestAnswer: true)
            #expect(visit.take(old, in: model) == nil && visit.take(firstNotice, in: model) == nil)
            #expect(model.messageJump == nil && model.latestAnswerFor == key)
            #expect(visit.takeLanding(for: key, pane: pane, in: model) == nil, "The stack has not accepted the tap")
            try accept()
            #expect(visit.takeLanding(for: key, pane: pane, in: model) == .showChat)
            #expect(model.latestAnswerFor == key)
            #expect(visit.takeLanding(for: key, pane: .chat, in: model) == .latestAnswer)
            #expect(model.latestAnswerFor == nil, "Already unread still consumes Done")
            #expect(visit.takeLanding(for: key, pane: .chat, in: model) == nil)

            model.open(key, latestAnswer: true)
            try accept()
            model.openLinked(key, item: "new")
            let jump = try #require(model.messageJump)
            #expect(model.latestAnswerFor == nil)
            try accept()
            #expect(!visit.canTakeInline(.message(jump.id), for: key, root: true, visible: true, in: model))
            #expect(visit.takeLanding(for: key, pane: pane, in: model) == .showChat)
            #expect(model.messageJump == jump)
            #expect(visit.takeLanding(for: key, pane: .chat, in: model) == .message(jump))
            #expect(visit.takeLanding(for: key, pane: .chat, in: model) == nil && model.messageJump == nil)
        }
    }

    @Test(arguments: [false, true], [false, true])
    func leavingAnAgentBeforeAppearanceRetiresOnlyItsOwnTarget(done: Bool, accepted: Bool) throws {
        try withPhone { model, _ in
            var first = try session("first-agent")
            first.assistant = false
            var second = first
            second.sessionID = "second-agent"
            model.adopt(first)
            model.adopt(second)
            let visit = model.phoneChats.agents
            for leaveTab in [false, true] {
                if done { model.open(first.key, latestAnswer: true) }
                else { model.openLinked(first.key, item: "stale") }
                let original = try #require(model.phoneAgentRequest)
                if accepted { #expect(visit.take(original, in: model) != nil) }
                if leaveTab { model.selectedTab = .assistant }
                else { model.open(second.key) }
                #expect(model.messageJump == nil && model.latestAnswerFor == nil)
                model.open(first.key)
                let plain = try #require(model.phoneAgentRequest)
                #expect(visit.take(original, in: model) == nil)
                #expect(visit.take(plain, in: model) != nil)
                #expect(visit.takeLanding(for: first.key, pane: .files, in: model) == nil)
            }
        }
    }

    @Test(arguments: [false, true])
    func acceptedPhoneTargetCannotLandAfterLeavingOrReselectingTheSameAgent(done: Bool) throws {
        try withPhone { model, _ in
            var row = try session("waiting-for-lines")
            row.assistant = false
            model.adopt(row)
            let key = row.key
            let visit = model.phoneChats.agents
            for returnViaTab in [true, false] {
                if done { model.open(key, latestAnswer: true) }
                else { model.openLinked(key, item: "not-loaded") }
                let owner = try #require(model.phoneAgentRequest)
                #expect(visit.take(owner, in: model) != nil)
                #expect(visit.takeLanding(for: key, pane: .chat, in: model) != nil)
                #expect(visit.delivery == nil && owner.ownsEntry(key, in: model))
                visit.cancelRestore() // a temporary cover is not another navigation
                #expect(owner.ownsEntry(key, in: model))
                if returnViaTab {
                    model.selectedTab = .assistant
                    model.selectHomeTab(.chats)
                } else {
                    model.open(key)
                    let reselect = try #require(model.phoneAgentRequest)
                    #expect(visit.take(reselect, in: model) != nil)
                }
                #expect(visit.selected == key && !owner.ownsEntry(key, in: model), "A late page cannot bring the old target back")
            }
        }
    }

    @Test(arguments: [false, true])
    func onlyTheCurrentUnwrittenPhoneJumpCanResumeAfterLosingFocus(done: Bool) throws {
        try withPhone { model, _ in
            var row = try session("first-position")
            row.assistant = false
            model.adopt(row)
            let key = row.key, visit = model.phoneChats.agents
            if done { model.open(key, latestAnswer: true) }
            else { model.openLinked(key, item: "target") }
            let request = try #require(model.phoneAgentRequest)
            #expect(visit.take(request, in: model) != nil)
            #expect(visit.takeLanding(for: key, pane: .chat, in: model) != nil && visit.delivery == nil)

            // Interrupt the real landing before it gets its first main-actor turn, twice.
            let run = ChatJumpRun()
            defer { run.cancel() }
            var position = PhoneAgentVisit.FirstPosition(request: request)
            for _ in 0..<2 {
                run.land { Issue.record("An interrupted task wrote a position") }
                position.queued = run.generation
                for pane in [SessionPane.files, .git, .terminal] {
                    #expect(position.interrupted(generation: run.generation, pane: pane, for: key, in: model) == nil)
                }
                let retry = try #require(position.interrupted(generation: run.generation, pane: .chat, for: key, in: model))
                run.cancel()
                #expect(position.interrupted(generation: run.generation, pane: .chat, for: key, in: model) == nil,
                        "A drag or another scroll has taken the list")
                #expect(retry.request == request && retry.queued == nil)
                position = retry
            }
            #expect(position.interrupted(generation: run.generation, pane: .chat, for: key, in: model) == nil,
                    "A visibility change with no queued write is not another jump")
            position.queued = run.generation
            model.open(key)
            #expect(position.interrupted(generation: run.generation, pane: .chat, for: key, in: model) == nil,
                    "A plain re-selection supersedes the target even on the same Agent")
        }
    }

    @Test func aNewPhoneJumpCanReadAnotherPageBeforeTheOldReadFinishes() throws {
        var reads = ChatScratch.EntrySearch()
        let initial = reads.begin(generation: 1, targeted: true)
        let old = try #require(initial)
        #expect(reads.begin(generation: 1, targeted: true) == nil)
        #expect(reads.begin(generation: 2, targeted: false) == nil, "Ordinary saved-place paging stays serialized")
        let replacement = reads.begin(generation: 2, targeted: true)
        let next = try #require(replacement)
        reads.finish(old) // old read failed while the new one waited for the network
        #expect(reads.begin(generation: 2, targeted: true) == nil)
        reads.finish(next)
        let recursive = reads.begin(generation: 2, targeted: true)
        let more = try #require(recursive)
        reads.finish(next) // returning from a recursive page must not unlock its successor
        #expect(reads.begin(generation: 2, targeted: true) == nil)
        reads.finish(more)
        #expect(reads.begin(generation: 3, targeted: false) != nil)
    }

    @Test func hiddenAgentRootLeavesPushedCardsAndNewerStarsAlone() throws {
        try withPhone { model, _ in
            var row = try session("card-agent")
            row.assistant = false
            model.adopt(row)
            let key = row.key
            let visit = model.phoneChats.agents
            model.open(key)
            let plain = try #require(model.phoneAgentRequest)
            #expect(visit.take(plain, in: model) != nil)
            model.selectedTab = .assistant
            let card = MessageJump(key: key, item: "", card: try permission(on: key, manager: "assistant"))
            model.messageJump = card
            var pushed: SessionKey?
            model.openInPage(key, push: { pushed = $0 })
            #expect(pushed == key && model.phoneAgentRequest == nil)
            #expect(!visit.canTakeInline(.message(card.id), for: key, root: true, visible: true, in: model))
            #expect(visit.canTakeInline(.message(card.id), for: key, root: false, visible: true, in: model))
            #expect(model.messageJump == card)
            model.open(key)
            let cardRequest = try #require(model.phoneAgentRequest)
            #expect(visit.take(cardRequest, in: model) != nil)
            #expect(visit.takeLanding(for: key, pane: .chat, in: model) == .message(card))

            model.openLinked(key, item: "old")
            let source = StarredSource(machine: key.machineID, session: key.sessionID, item: "saved", conversation: .agent, fingerprint: nil)
            let star = MessageJump(key: key, item: source.item, starred: source)
            model.messageJump = star
            model.open(key)
            let latest = try #require(model.phoneAgentRequest)
            #expect(visit.take(latest, in: model) != nil)
            #expect(visit.takeLanding(for: key, pane: .chat, in: model) == .message(star))
            model.openLinked(key, item: "obsolete")
            model.messageJump = card
            model.leavePhoneAgentRequest()
            #expect(model.messageJump == card, "Cancelling an older link cannot erase another stack's target")
        }
    }

    @Test(arguments: ["detail", "list", "search", "select", "link", "switchOff", "manager"])
    func coalescedLookupRestoresOnPublicationButCannotStealANewerChoice(event: String) async throws {
        let name = "test-phone-" + UUID().uuidString
        let defaults = try #require(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        let model = try makePhone(name: name, defaults: defaults)
        var a = try session("agent-a"), b = try session("agent-b")
        a.assistant = false
        b.assistant = false
        let visit = model.phoneChats.agents
        model.selectedTab = .chats
        model.applySessions([a.machineRef: [a, b]])
        visit.open(a.key, in: model)
        visit.showList()
        model.applySessions([a.machineRef: [b]])

        // Hold a real detail read across a tab round trip. The second call joins the running
        // FetchHint and returns *before* the owner of the read publishes its result.
        let hub = FakeHub()
        let list = "/api/v1/sessions"
        var api = hub.client
        api.sessionLookup = true
        model.apiForTests = api
        let (arrivals, started) = AsyncStream<Void>.makeStream()
        let (release, finish) = AsyncStream<Void>.makeStream()
        let answer = Data(#"{"sessions":[{"machine_id":"box","session_id":"agent-a","manager":"assistant","title":"A","status":"idle"}],"total":1,"revision":"one"}"#.utf8)
        hub.onAsync("GET", list) { _ in
            started.yield(())
            for await _ in release { break }
            try Task.checkCancellation()
            return answer
        }
        let first = try #require(visit.enter(in: model))
        for await _ in arrivals { break }
        model.selectedTab = .assistant
        model.selectedTab = .chats
        let joined = try #require(visit.enter(in: model))
        await joined.value
        #expect(hub.sent("GET", list).count == 1)
        #expect(visit.pending != nil && visit.selected == nil)
        switch event {
        case "list": model.applySessions([a.machineRef: [a, b]])
        case "search": visit.cancelRestore()
        case "select": visit.open(b.key, in: model)
        case "link": model.open(b.key)
        case "switchOff": model.setPhoneChats(false)
        case "manager": visit.bind(.init(group: "", account: "other", assistant: "second"))
        default: break
        }
        finish.finish()
        await first.value
        started.finish()
        #expect(!first.isCancelled)
        #expect(visit.pending == nil)
        switch event {
        case "detail", "list": #expect(visit.selected == a.key)
        case "select": #expect(visit.selected == b.key && visit.saved?.key == b.key)
        case "link": #expect(model.openChat == b.key && visit.selected == nil)
        default: #expect(visit.selected == nil)
        }
    }

    @Test func replacementAtTheSameAddressRejectsLateLinksAndNewAgentReturns() async throws {
        let name = "test-agent-link-" + UUID().uuidString
        let defaults = try #require(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        let model = try makePhone(name: name, defaults: defaults)
        let key = SessionKey(machineID: "box", sessionID: "abcd1234")
        let hub = FakeHub()
        var api = hub.client
        api.sessionLookup = true
        model.apiForTests = api
        let creation = PhoneAgentVisit.Request(in: model, group: key.group)
        hub.on("GET", "/api/v1/sessions") { _ in
            model.registry.hubs[0].id = "replacement"
            model.buildLinks()
            return Data(#"{"sessions":[{"machine_id":"box","session_id":"abcd1234","status":"idle","title":"Previous"}],"total":1}"#.utf8)
        }
        model.openLinkedAgent(key, item: "old-message")
        await model.archivedLinkLookup?.value
        #expect(!hub.sent("GET", "/api/v1/sessions").isEmpty)
        #expect(!creation.ownsResponse(in: model))
        #expect(model.openChat == nil && model.messageJump == nil && model.latest(key) == nil)
        let next = PhoneAgentVisit.Request(in: model, group: key.group)
        model.openChat = key
        #expect(next.ownsResponse(in: model) && !next.current(in: model))
        #expect(model.phoneChats.agents.saved == nil)
        await model.phoneChats.replacement?.value
    }

    @Test func replacingAPairingInTheSameGroupCannotInheritDraftsOrOverrideADirectOpen() async throws {
        let suite = "test-chat-owner-" + UUID().uuidString
        let defaults = try #require(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let folder = FileManager.default.temporaryDirectory.appending(path: suite)
        let config = ServerConfig(url: URL(string: "https://example.com")!, token: "sample")
        let first = HubRegistry(hubs: [PairedHub(id: "first", config: config)])
        let second = HubRegistry(hubs: [PairedHub(id: "second", config: config)])
        let model = AppModel(stateFolder: folder, readHubRegistry: { .registry(first) }, hubSelectionDefaults: defaults,
                             homeDefaults: defaults)
        let row = try session("ordinary")
        let main = try session("main")
        model.applySessions([main.machineRef: [main, row]])
        model.setPhoneChats(true)
        let original = try #require(model.phoneChatScope)
        model.setDraft("Original", for: main.key)
        model.setDraft("Keep", for: row.key)
        model.openAssistantConversation(row.key)
        model.registry = second
        model.buildLinks()
        let replacement = try #require(model.phoneChatScope)
        #expect(replacement != original)
        #expect(model.drafts[main.key] == nil && model.draftState(row.key).text.isEmpty)
        model.openAssistantConversation(row.key)
        model.phoneChats.resume(replacement, in: model)
        #expect(model.assistantCurrent == row.key && defaults.string(forKey: replacement.choiceKey) == row.key.path)
        model.setDraft("Second", for: main.key)
        await model.phoneChats.replacement?.value
        model.registry = first
        model.buildLinks()
        model.setDraft("New", for: row.key)
        model.setDraft("", for: row.key)
        await model.phoneChats.replacement?.value
        #expect(model.drafts[main.key] == "Original" && model.drafts[row.key] == nil)
        model.registry = second
        model.buildLinks()
        await model.phoneChats.replacement?.value
        #expect(model.drafts[main.key] == "Second")
    }

    @Test func anOpenBeforeTheFirstRefreshBindsTheNewOwner() throws {
        try withPhone { model, defaults in
            let prior = try #require(model.phoneChatScope)
            model.registry.hubs[0].id = "next"
            let next = try #require(model.phoneChatScope)
            let ordinary = try session("ordinary").key
            model.openAssistantConversation(ordinary)
            model.phoneChats.resume(next, in: model)
            #expect(model.assistantCurrent == ordinary)
            #expect(defaults.object(forKey: prior.choiceKey) == nil)
            #expect(defaults.string(forKey: next.choiceKey) == ordinary.path)
        }
    }

    @Test func anExplicitOpenWaitsForItsRowAndNeverStealsAnotherAssistantsPlace() throws {
        try withPhone { model, defaults in
            let scope = try #require(model.phoneChatScope)
            let late = try session("late")
            let other = try session("other", manager: "second")
            model.openAssistantConversation(late.key)
            #expect(defaults.object(forKey: scope.choiceKey) == nil)
            model.applySessions([late.machineRef: [late]], complete: false)
            #expect(defaults.string(forKey: scope.choiceKey) == late.key.path)
            model.openAssistantConversation(other.key, manager: "second")
            model.applySessions([other.machineRef: [other, late]], complete: false)
            #expect(model.assistantCurrent == other.key)
            #expect(defaults.string(forKey: scope.choiceKey) == late.key.path)
        }
    }

    @Test func aHistoryOnlyAnswerEndsRestorationButNotAnExplicitOpen() throws {
        try withPhone { model, defaults in
            let scope = try #require(model.phoneChatScope)
            var row = try session("history")
            row.unlisted = true
            defaults.set(row.key.path, forKey: scope.choiceKey)
            model.phoneChats.setEnabled(false)
            model.setPhoneChats(true)
            #expect(model.assistantCurrent == row.key)
            model.holdHistory(row)
            #expect(model.assistantCurrent == model.assistantMain)
            #expect(defaults.object(forKey: scope.choiceKey) == nil)
            model.openAssistantConversation(row.key)
            model.holdHistory(row)
            #expect(model.assistantCurrent == row.key)
        }
    }

    @Test func lateStarterReadCannotReplaceTypingErasureOrASentDraft() {
        let draft = StarterDraft()
        var edits: [String] = []
        draft.didEdit = { edits.append($0) }
        draft.restore("Saved", for: 0)
        #expect(draft.text == "Saved" && edits.isEmpty)
        draft.text = "Typing"
        draft.restore("Earlier", for: 0)
        #expect(draft.text == "Typing")
        draft.text = ""
        draft.restore("Earlier", for: 0)
        #expect(draft.text.isEmpty && edits == ["Typing", ""])
        let sent = StarterDraft()
        sent.sent()
        sent.restore("Earlier", for: 0)
        #expect(sent.text.isEmpty)
    }

    @Test func barEditsAreLocalAndTransactionalIncludingAnEmptySearch() throws {
        try withPhone { model, defaults in
            let bar = PhoneBarEditor()
            let scope = try #require(model.phoneChatScope)
            model.phoneChats.saveBar([], for: scope)
            bar.follow(model)
            defer { bar.stop() }
            let agent = try #require(bar.main.first { $0.id == "agents" })
            let legacy = defaults.stringArray(forKey: "shell.tabs.pins")
            bar.query = "no such destination"
            #expect(bar.main.isEmpty)
            bar.edit()
            #expect(bar.query.isEmpty && !bar.main.isEmpty)
            bar.choose(agent)
            #expect(bar.tabs.map(\.id) == ["assistant", "agents", "more"])
            bar.cancel()
            #expect(bar.tabs.map(\.id) == ["assistant", "more"])
            bar.edit()
            bar.choose(agent)
            bar.confirm(in: model)
            #expect(model.phoneChats.bar == ["agents"])
            #expect(defaults.stringArray(forKey: "shell.tabs.pins") == legacy)
            bar.edit()
            bar.place(agent, at: nil)
            bar.stop()
            #expect(!bar.editing && bar.tabs.map(\.id) == ["assistant", "agents", "more"])
        }
    }
}
