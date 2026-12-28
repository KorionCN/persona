import SwiftUI
import PersonaModuleAPI
import PersonaWire

/// Local to one phone shell. The ordinary grouping and Highlights preferences are left alone.
@MainActor @Observable final class PhoneAgentDirectory {
    var grouping: DevGrouping = .recent
    var highlights = false
    func reset() { grouping = .recent; highlights = false }
}

extension EnvironmentValues {
    @Entry var phoneAgentDirectory: PhoneAgentDirectory? = nil
}

#if os(iOS)
/// The selected Agent is a root, not a push. The edge therefore belongs to history only here;
/// Files, workspaces and nested routes keep their own back gestures and the original destinations.
struct PhoneAgentHome: View {
    let shell: ShellState
    @Environment(AppModel.self) private var model
    @Environment(\.builtTree) private var builtTree
    @Environment(\.shownTree) private var shownTree
    @State private var still = StackStillWatcher()
    @State private var space = SpaceOpener()
    @State private var push = SplitPush()

    var body: some View {
        @Bindable var shell = shell
        let path = $shell.phoneAgentPath
        NavigationStack(path: path) {
            root
                .toolbarVisibility(.hidden, for: .navigationBar)
                .background { StackStillProbe(watcher: still) }
                .modifier(AgentsDestinations(path: path))
        }
        .environment(\.splitPush, push.set { value in path.wrappedValue.append(value) })
        .environment(\.openSpace, space.set { id in path.wrappedValue.append(SpaceRoute(id: id)) })
        .onChange(of: shell.isCoveringTab) { _, covered in if covered { model.phoneChats.agents.cancelRestore() } }
        .onChange(of: shell.phoneAgentPath.isEmpty, initial: true) { _, empty in shell.workAtRoot = empty }
        .onChange(of: model.openChat, initial: true) { _, key in if key != nil { takeOpen() } }
        .onChange(of: model.openPersonalAgent, initial: true) { _, agent in if agent != nil { takeOpen() } }
        .onChange(of: model.phoneChats.agents.selected) { _, key in
            if key == nil, shell.drawer.isOut, shell.page == 1, !shell.isCoveringTab { shell.drawer.close() }
        }
    }

    @ViewBuilder private var root: some View {
        if let key = model.phoneChats.agents.selected {
            ChatView(key: key, readingOwner: model.phoneChats.scope?.suffix, phoneAgentRoot: true)
                .id(key)
                .modifier(PhoneAgentFront(drawer: shell.drawer))
        } else {
            PhoneAgentList(shell: shell, drawer: false)
        }
    }

    private func takeOpen() {
        let request = model.agentsNavigationRevision
        let owner = model.phoneChats.scope
        still.whenStill {
            if let builtTree, let shown = shownTree?.tree, shown !== builtTree { return }
            guard model.usesPhoneChats, model.agentsNavigationRevision == request,
                  owner == model.phoneChats.scope, model.openChat != nil || model.openPersonalAgent != nil else { return }
            if shell.drawer.isOut { shell.drawer.close() }
            shell.phoneEditorOpen = false
            shell.phoneAgentPath = NavigationPath()
            if let key = model.openChat {
                model.phoneChats.agents.open(key, in: model)
                model.openChat = nil
            } else if let bot = model.openPersonalAgent {
                model.phoneChats.agents.showList()
                shell.phoneAgentPath.append(PersonalAgentsRoute())
                shell.phoneAgentPath.append(bot)
                model.openPersonalAgent = nil
            }
        }
    }
}

/// The badge is the shell's, including its unknown state, not a count of this page's rows.
struct PhoneAgentHistoryButton: View {
    let shell: ShellState
    @Environment(AppModel.self) private var model

    var body: some View {
        ShellCircleButton(symbol: Theme.Icon.agents, label: String(localized: "Agents"),
                          id: "phone-agent-history", history: true, phoneMore: true) {
            shell.drawer.open()
        }
        .overlay(alignment: .topTrailing) { SidebarWaitingBadge().accessibilityHidden(true) }
        .accessibilityValue(model.agentsWaiting.map { StateName.count(.needsYou, $0) } ?? "")
    }
}

private struct PhoneAgentFront: ViewModifier {
    @Environment(\.tabIsActive) private var active
    let drawer: AssistantDrawer
    func body(content: Content) -> some View {
        content.environment(\.tabIsActive, active && !drawer.isOut && !drawer.closingHistory)
    }
}

/// Both first entry and history use the real AgentsList, including its feed, menus, confirmations,
/// child rows, machine filters, search plan and paging. Never run two copies of the feed.
struct PhoneAgentList: View {
    let shell: ShellState
    let drawer: Bool
    @Environment(AppModel.self) private var model
    @Environment(\.newAgentShown) private var newAgent
    @Environment(\.tabIsActive) private var active
    @Environment(\.scenePhase) private var phase
    @State private var header = AgentsHeader()
    @State private var menu = AgentsListMenu.Actions()
    @State private var bots = PersonalAgentEntryModel()
    @State private var query = ""
    @State private var searching = false
    @State private var spaceAt: [Int: String] = [:]
    @State private var subagents = SubagentsOverviewOpener()

    private var visible: Bool { drawer ? shell.drawer.isOut : active && shell.phoneAgentPath.isEmpty }

    private var creation: Binding<Bool> {
        Binding(get: { newAgent?.wrappedValue == true }, set: { show in
            if show { claimList(); Keyboard.dismiss() }
            newAgent?.wrappedValue = show
        })
    }

    var body: some View {
        VStack(spacing: Theme.Space.s) {
            bar
            directory.stackSegment()
        }
        .environment(header)
        .environment(\.phoneAgentDirectory, shell.phoneDirectory)
        .environment(\.tabIsActive, visible)
        .environment(\.openSubagentsOverview, subagents.set { key in
            AgentMenuRouting.shared.open(.subagents, at: key)
            open(key)
        })
        .background(Theme.pageBackground.ignoresSafeArea())
        .accessibilityElement(children: .contain)
        .accessibilityAddTraits(drawer ? .isModal : [])
        .accessibilityAction(.escape) { close() }
        .onChange(of: newAgent?.wrappedValue) { _, creating in if creating == true { claimList() } }
        .onChange(of: shell.phoneDirectory.grouping) { _, _ in claimList() }
        .onChange(of: visible) { _, shown in
            if !shown { searching = false; query = "" }
        }
        .task(id: (visible && phase == .active) ? model.api.map { PersonalAgentEntryModel.Connection($0) } : nil) {
            if visible && phase == .active { await bots.watch(model.api) }
        }
    }

    private var bar: some View {
        HStack(spacing: Theme.Space.s) {
            if drawer {
                ShellCircleButton(symbol: Theme.Icon.close, label: String(localized: "Close Sidebar"),
                                  id: "phone-agent-close", action: close)
            }
            Text("Agents").font(Theme.Font.heading).lineLimit(1).accessibilityAddTraits(.isHeader)
            Spacer(minLength: Theme.Space.flush)
            Menu { AgentsListMenu(actions: menu, inline: true) } label: { ShellCircleLabel(symbol: Theme.Icon.more) }
                .buttonStyle(.plain)
                .accessibilityLabel("Display")
                .accessibilityIdentifier("agents-options")
            if SecondaryLayout<AgentDirectoryPlacement>(model.hub).shows(.newAgent) {
                ShellCircleButton(symbol: Theme.Icon.compose, label: String(localized: "New Session [Chats View 58e21b]"),
                                  id: "agents-new") { creation.wrappedValue = true }
            }
        }
        .padding(.horizontal, Theme.Space.l)
        .padding(.top, Theme.Space.s)
        .shellTopBarScaled()
    }

    private var directory: some View {
        @Bindable var shell = shell
        return AgentsList(path: $shell.phoneAgentPath, spaceAt: $spaceAt, query: $query, searching: $searching,
                          searchedBeforePush: .constant(nil), showNew: creation, menuActions: menu,
                          ownsTop: true, showsPersonalEntry: bots.isAvailable(for: model.api),
                          personalCount: bots.count(for: model.api), listedBotChats: bots.botChats(for: model.api),
                          refreshPersonalEntry: { [bots, model] in if let api = model.api { await bots.refresh(api) } },
                          beginSearch: { claimList(); searching = true }, phoneOpen: open)
    }

    private func claimList() { model.phoneChats.agents.cancelRestore() }

    private func close() {
        claimList()
        Keyboard.dismiss()
        if drawer { shell.drawer.close() }
        else if searching { searching = false; query = "" }
    }

    private func open(_ value: any Hashable) {
        guard visible, shell.page == 1, !shell.isCoveringTab, model.usesPhoneChats,
              model.phoneChats.scope == model.phoneChatScope else { return }
        claimList()
        Keyboard.dismiss()
        if let key = value as? SessionKey {
            model.open(key)
        } else {
            if drawer { shell.drawer.close() }
            shell.phoneAgentPath.append(value)
        }
    }
}
#endif
