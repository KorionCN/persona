package persona.feature.assistant

import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.test.assertCountEquals
import androidx.compose.ui.test.junit4.createComposeRule
import androidx.compose.ui.test.onAllNodesWithTag
import androidx.compose.ui.test.onAllNodesWithText
import androidx.compose.ui.test.onNodeWithTag
import androidx.compose.ui.test.onNodeWithText
import androidx.compose.ui.test.performClick
import androidx.test.ext.junit.runners.AndroidJUnit4
import org.junit.Assert.assertEquals
import org.junit.Rule
import org.junit.Test
import org.junit.runner.RunWith
import org.robolectric.annotation.Config
import persona.core.contracts.api.SidebarPageGroup
import persona.core.contracts.api.SidebarPrefs
import persona.core.designsystem.NavItem
import persona.core.designsystem.PersonaTheme
import persona.core.designsystem.icons.PersonaIcons

@RunWith(AndroidJUnit4::class)
@Config(sdk = [35], qualifiers = "en-w400dp-h900dp-xhdpi")
class SidebarPageSectionsTest {
    @get:Rule val rule = createComposeRule()

    @Test fun defaultVisibilityShowsEverydayBuiltInsAndKeepsExtensionsVisible() {
        var opened: String? = null
        var moreExpanded by mutableStateOf(false)
        val extensions = listOf(
            NavItem("extension:ext/ungrouped", "Ungrouped Ext", PersonaIcons.skills, badge = 2),
            NavItem("extension:fin/p1", "Fin 1", PersonaIcons.skills, groupId = "finance", groupTitle = "Finance"),
            NavItem("extension:fin/p2", "Fin 2", PersonaIcons.skills, groupId = "finance", groupTitle = "Finance"),
            NavItem("extension:fin/p3", "Fin 3", PersonaIcons.skills, groupId = "finance", groupTitle = "Finance"),
            NavItem("extension:fin/p4", "Fin 4", PersonaIcons.skills, groupId = "finance", groupTitle = "Finance"),
        )
        var enabled by mutableStateOf(emptyList<String>())
        rule.setContent {
            PersonaTheme(reduceMotion = true) {
                val entries = buildSidebarPageEntries(
                    onInbox = { opened = "inbox" },
                    inboxCount = 1,
                    showTodos = true,
                    onTodos = { opened = "todos" },
                    todoCount = 0,
                    showSchedule = true,
                    showKnowledge = true,
                    onHealth = { opened = "health" },
                    onInfo = { opened = it.name },
                    pages = extensions,
                    onPage = { opened = it },
                    shadedPlace = null,
                    onSettings = { opened = "settings" },
                    onPublishedPages = { opened = "published" },
                )
                LazyColumn {
                    sidebarPageSections(
                        entries = entries,
                        prefs = SidebarPrefs.Empty,
                        sidebarEnabled = enabled,
                        drawer = false,
                        merged = false,
                        moreExpanded = moreExpanded,
                        onToggleMore = { moreExpanded = !moreExpanded },
                    )
                }
            }
        }
        // With no hub answer (empty sidebarEnabled), built-ins stay hidden; the first 3 grouped extensions are visible,
        // ungrouped extension and 4th grouped extension wait under More. Engineering items never appear in Places.
        rule.onAllNodesWithText("Inbox").assertCountEquals(0)
        rule.onAllNodesWithText("To-dos").assertCountEquals(0)
        rule.onNodeWithText("Finance").assertExists()
        rule.onNodeWithText("Fin 1").assertExists()
        rule.onNodeWithText("Fin 3").assertExists()
        rule.onNodeWithTag("sidebar-more-toggle").assertExists()
        rule.onAllNodesWithText("Scheduled tasks").assertCountEquals(0)
        rule.onAllNodesWithText("Knowledge").assertCountEquals(0)
        rule.onAllNodesWithText("Health").assertCountEquals(0)
        rule.onAllNodesWithText("Ungrouped Ext").assertCountEquals(0)
        rule.onAllNodesWithText("Fin 4").assertCountEquals(0)
        rule.onAllNodesWithText("Settings").assertCountEquals(0)
        rule.onAllNodesWithText("Session info").assertCountEquals(0)
        rule.onAllNodesWithText("Launcher").assertCountEquals(0)

        // Expanding More before opt-in reveals only folded extension pages (built-ins stay hidden).
        rule.onNodeWithTag("sidebar-more-toggle").performClick()
        rule.onAllNodesWithTag("sidebar-more-item-published").assertCountEquals(0)
        rule.onAllNodesWithTag("sidebar-more-item-routines").assertCountEquals(0)
        rule.onAllNodesWithTag("sidebar-more-item-kb").assertCountEquals(0)
        rule.onAllNodesWithTag("sidebar-more-item-health").assertCountEquals(0)
        rule.onAllNodesWithTag("sidebar-more-item-settings").assertCountEquals(0)
        rule.onNodeWithTag("sidebar-more-item-p:ext/ungrouped").assertExists().performClick()
        assertEquals("extension:ext/ungrouped", opened)
        rule.onNodeWithTag("sidebar-more-item-p:fin/p4").assertExists()

        // The hub's current default enables the everyday pages; the top set keeps them in the main list, while
        // Health waits under More even though enabled.
        rule.runOnIdle {
            enabled = listOf("inbox", "todos", "routines", "kb", "health", "settings")
        }
        rule.waitForIdle()
        rule.onNodeWithText("Inbox").assertExists()
        rule.onNodeWithText("To-dos").assertExists()
        rule.onNodeWithText("Scheduled tasks").assertExists()
        rule.onNodeWithText("Knowledge").assertExists()
        rule.onNodeWithText("Settings").assertExists().performClick()
        assertEquals("settings", opened)
        // Health is enabled but not a default top page, so it is reachable under More.
        rule.onNodeWithTag("sidebar-more-toggle").assertExists()
        rule.onNodeWithTag("sidebar-more-item-health").assertExists().performClick()
        assertEquals("health", opened)

        // Collapsing More hides the folded rows again.
        rule.onNodeWithTag("sidebar-more-toggle").performClick()
        rule.waitForIdle()
        rule.onAllNodesWithTag("sidebar-more-item-health").assertCountEquals(0)
    }

    @Test fun settingsFollowsCustomGroupsWhenOptedInAndHidesWhenDisabled() {
        var opened: String? = null
        var prefs by mutableStateOf(
            SidebarPrefs(
                groups = listOf(
                    SidebarPageGroup("u:daily", "Daily"),
                    SidebarPageGroup(""),
                ),
                assign = mapOf("inbox" to "u:daily", "settings" to "u:daily"),
            ),
        )
        var enabled by mutableStateOf(listOf("inbox", "todos", "settings"))
        var moreExpanded by mutableStateOf(false)
        val ext = listOf(
            NavItem("extension:fin/budget", "Budget", PersonaIcons.skills, groupId = "finance", groupTitle = "Finance"),
        )
        rule.setContent {
            PersonaTheme(reduceMotion = true) {
                val entries = buildSidebarPageEntries(
                    onInbox = {},
                    inboxCount = 0,
                    showTodos = true,
                    onTodos = {},
                    todoCount = 0,
                    showSchedule = false,
                    showKnowledge = false,
                    onHealth = null,
                    onInfo = {},
                    pages = ext,
                    onPage = {},
                    shadedPlace = null,
                    onSettings = { opened = "settings" },
                )
                LazyColumn {
                    sidebarPageSections(
                        entries = entries,
                        prefs = prefs,
                        sidebarEnabled = enabled,
                        drawer = true,
                        merged = false,
                        moreExpanded = moreExpanded,
                        onToggleMore = { moreExpanded = !moreExpanded },
                    )
                }
            }
        }
        rule.onNodeWithText("Daily").assertExists()
        rule.onNodeWithText("Pages").assertExists()
        rule.onNodeWithText("Finance").assertExists()
        rule.onNodeWithText("Budget").assertExists()
        // Settings is a default top page and explicitly assigned to Daily, so it renders there.
        rule.onNodeWithText("Settings").assertExists().performClick()
        assertEquals("settings", opened)
        // Todos is a default top page too: with no explicit group assignment it stays in Pages.
        rule.onNodeWithText("To-dos").assertExists()
        rule.onAllNodesWithTag("sidebar-more-toggle").assertCountEquals(0)

        // Folding every enabled page under More keeps More visible and Settings inside More.
        opened = null
        prefs = SidebarPrefs(hidden = listOf("inbox", "todos", "p:fin/budget", "settings"))
        rule.waitForIdle()
        rule.onNodeWithTag("sidebar-more-toggle").assertExists().performClick()
        rule.onNodeWithTag("sidebar-more-item-settings").assertExists().performClick()
        assertEquals("settings", opened)

        // Resetting sidebarEnabled hides all built-in pages (including Settings) while keeping extension pages visible.
        enabled = emptyList()
        rule.waitForIdle()
        rule.onAllNodesWithTag("sidebar-more-item-settings").assertCountEquals(0)
        rule.onNodeWithTag("sidebar-more-item-p:fin/budget").assertExists()
    }
}
