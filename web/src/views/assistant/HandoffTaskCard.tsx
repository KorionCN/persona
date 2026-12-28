// A hand-off's card in the main conversation (HandoffGroup.tsx's runs, Tasks.tsx's new Agent under a message): its own
// module, so the first screen carries none of it. The runs already come from HandoffGroup's chunk; the one Tasks.tsx
// draws loads with it.
import { useRpgRoleIcons } from "../../ui/RpgRoleIcon";
// The card an Agent the conversation handed work to is drawn as (#5096): cindy's SessionHandoffCard in Persona's tokens.
// One card per Agent a dispatch started or a task took over, in the chat where it happened; a click opens that Agent's
// own page (lib/handoff.ts), never a panel. Before its Agent is up the card stands for the task: starting, or why it
// did not start, in plain words (lib/start-failure.ts; the task's Needs you row has Retry and Remove). It is the task's
// only card in the chat (#8237): a turn the model service cut off shows on it too, in place, with why.
import { lazy, Suspense, useEffect } from "react";
import { openAgent, openTask } from "../../lib/handoff";
import { collaborationAgentName, isMarked, markId, providerAgent, sessionAgent } from "../../lib/agent-kind";
import { roleMention } from "../../lib/collaboration-role-reads";
import { useCollaborationRole } from "../../lib/use-collaboration-role";
import { sameManager, useShownManager } from "../../lib/manager-choice";
import { startFailureCardLine } from "../../lib/start-failure";
import { failedToStart, interruption, isSupersededFailedStart, todoStatus, todoStatusLabel, TODO_STATUS_INFO, type Todo } from "../../lib/todos";
import { stateOf, when } from "../../lib/format";
import { stateName, waitName, type StateName } from "../../lib/state-labels";
import { ensureTodo, taskSessionLookup, useStore, type State } from "../../lib/store";
import { PHONE, useMedia } from "../../lib/viewport";
import type { Session, StatusMarkState } from "../../lib/types";
import { cx, useNow } from "../../ui/atoms";
import { Icon } from "../../ui/icons";
import { StatusMark } from "../../ui/StatusMark";
import { ROLE_ACTIVITY_CHIP, ROLE_ACTIVITY_ROW, ROLE_ACTIVITY_SURFACE, RoleActivityContent } from "../chat/CollaborationHeader";
import { t } from "../../i18n";
import { type Handoff } from "./Handoff";

// The action and its strings load only for a task that has a report.
const LazyTaskResultStatus = lazy(() => import("./TaskResultStatus").then((m) => ({ default: m.TaskResultStatus })));
// The role-pipeline launch receipt loads only when collaboration_roles is on and the task has a role_pipeline.
const LazyPipelineLaunchReceipt = lazy(() => import("./PipelineLaunchReceipt"));

/** cindy's short id: the first 8 and last 4 characters ("83639512…7ed0"). Only in the card's tooltip: the Assistant's
 *  chat keeps ids out of sight (super rule 4). */
export function shortSessionId(id: string): string {
  return id.length <= 13 ? id : `${id.slice(0, 8)}…${id.slice(-4)}`;
}

/** The Agent's session as the store has it now, including open-task rows paged outside sessionSummaries. */
export function sessionIn(s: State, mid: string, sid: string): Session | undefined {
  return taskSessionLookup(s)(mid, sid);
}

/** "last active 3 minutes ago", from the Agent's latest step or update; undefined without either. `compact`: a phone's
 *  narrow card, where the time alone follows the history mark ("3 min. ago"). */
export function lastActive(session: Pick<Session, "activity_at" | "updated_at"> | undefined, now = Date.now(), compact = false): string | undefined {
  const at = session?.activity_at || session?.updated_at;
  const ts = at ? Date.parse(at) : NaN;
  if (!Number.isFinite(ts)) return undefined;
  if (compact) return when(at, now) || undefined;
  if (now - ts < 45_000) return t("assistant-tasks.handoff_active_now");
  const words = when(at, now);
  return words ? t("assistant-tasks.handoff_last_active", { when: words }) : undefined;
}

/** Presentation for a narrow Core Task summary row when its live Agent session is not in memory yet. */
function narrowPhaseLook(todo: Todo): { mark: StatusMarkState; word: string; wordState: string; tone?: string; since?: string } | undefined {
  if (todo.phase === undefined) return undefined;
  if (failedToStart(todo)) {
    return { mark: "error", word: stateName("failed"), wordState: "failed", tone: "font-medium text-red", since: todo.idle?.since };
  }
  switch (todo.phase) {
    case "working": {
      if (todo.working?.reason === "starting") return undefined;
      if (todo.working?.reason === "reviewing") {
        return { mark: "working", word: todoStatusLabel(todo, "follow_up"), wordState: "working", since: todo.working.since };
      }
      if (todo.working?.reason === "background") {
        return { mark: "working", word: stateName("waiting"), wordState: "working", since: todo.working.since };
      }
      return { mark: "working", word: stateName("working"), wordState: "working", since: todo.working?.since };
    }
    case "needs_you":
      return { mark: "needs_you", word: stateName("needs_you"), wordState: "needs_you", tone: "font-medium text-status-needs-ink" };
    case "pending_review":
      return { mark: "needs_you", word: todoStatusLabel(todo, "follow_up"), wordState: "needs_you", tone: "font-medium text-status-needs-ink" };
    case "waiting":
      return { mark: "idle", word: todoStatusLabel(todo, todoStatus(todo)), wordState: "waiting" };
    case "idle": {
      const r = todo.idle?.reason;
      if (!r || r === "not_started") return undefined;
      if (r === "queued") return { mark: "idle", word: stateName("queued"), wordState: "queued", since: todo.idle?.since };
      if (r === "start_failed") return { mark: "error", word: stateName("failed"), wordState: "error", tone: "font-medium text-red", since: todo.idle?.since };
      const st = todoStatus(todo);
      const stateKey: StateName = st === "unread" ? "unread" : r === "computer_offline" ? "offline" : "idle";
      return { mark: st === "unread" ? "unread" : r === "computer_offline" ? "offline" : "idle", word: stateName(stateKey), wordState: stateKey, since: todo.idle?.since };
    }
    default:
      return undefined;
  }
}

/** `row`: one row of a hand-off group's card (HandoffGroup.tsx), no card of its own, its open arrow on hover. */
export function HandoffCard({ handoff, row, carriedOver }: { handoff: Handoff; row?: boolean; carriedOver?: boolean }) {
  const { mid, sid, todo, failure, wake } = handoff;
  const agent = mid && sid ? { mid, sid } : undefined;
  const session = useStore((s) => (agent ? sessionIn(s, agent.mid, agent.sid) : undefined));
  const todoItem = useStore((s) => (todo ? s.todos.find((x) => x.id === todo) : undefined));
  const missingTodoId = todoItem || handoff.ended ? undefined : handoff.missingTodoId;
  const todoWriteSeq = handoff.todoWriteSeq;
  useEffect(() => {
    if (missingTodoId) void ensureTodo(missingTodoId, todoWriteSeq);
  }, [missingTodoId, todoWriteSeq]);
  const shown = useShownManager();
  const manager = handoff.manager ?? todoItem?.manager ?? session?.manager ?? shown;
  const rolesEnabled = useStore((s) => s.assistant?.collaboration_roles === true && sameManager(s.assistant.manager, manager));
  const rpgIcons = useRpgRoleIcons();
  const covered = !agent && Boolean(handoff.covered || (todoItem && isSupersededFailedStart(todoItem)));
  const coveredTargetId = covered ? (handoff.coveredTodoId || todoItem?.view?.line?.args?.todo_id?.trim() || undefined) : undefined;
  const coveredFallbackTitle = useStore((s) =>
    covered && coveredTargetId && !handoff.coveredTodoTitle && !todoItem?.view?.line?.args?.todo_title
      ? s.todos.find((x) => x.id === coveredTargetId)?.title
      : undefined,
  );
  const coveredTargetTitle = covered
    ? (handoff.coveredTodoTitle || todoItem?.view?.line?.args?.todo_title?.trim() || coveredFallbackTitle?.trim() || undefined)
    : undefined;
  const result = todoItem?.result_report;
  const closed = Boolean(todoItem?.done_at);
  const linkedAgent = agent ? todoItem?.agents?.find((a) => a.machine_id === agent.mid && a.session_id === agent.sid) : undefined;
  useNow(60_000, Boolean(agent)); // "last active" moves on by the minute
  // the task's own words lead (P6 N1, the owner 2026-12-06): the Agent's session title, often a branch-like code
  // name, is in the row's tooltip and on the Agent's page
  const agentTitle = session?.title?.trim() || handoff.agentTitle?.trim() || "";
  const title = handoff.title?.trim() || agentTitle || t("assistant-tasks.task_fallback");
  const launcherKind = handoff.launcher && markId(handoff.launcher);
  const knownKind = handoff.agentKind && handoff.agentKind !== "unknown" ? handoff.agentKind
    : launcherKind && (isMarked(launcherKind) || launcherKind === "omp") ? launcherKind : undefined;
  const runningAgent = session && sessionAgent(session);
  const hasRunningAgent = runningAgent && (runningAgent.agent || runningAgent.label || !knownKind);
  const recordedEngine = hasRunningAgent ? runningAgent.agent : knownKind && providerAgent(knownKind, handoff.launcher);
  const role = useCollaborationRole(rolesEnabled && Boolean(handoff.preset), {
    handle: handoff.preset, presetDisplayName: handoff.presetDisplayName, engine: recordedEngine,
  }, manager);
  const engine = rolesEnabled ? role.engine : recordedEngine;
  const executionAgent = hasRunningAgent || engine ? collaborationAgentName(engine ?? "", runningAgent?.label) : undefined;
  const binding = carriedOver || covered ? "" : [rolesEnabled && role.name && roleMention(role.name), executionAgent].filter(Boolean).join(" · ");
  const interactive = Boolean(agent || (covered ? (coveredTargetId || todo) : todo));
  // the chip says only where the Agent came from (P6 N2, the owner 2026-12-06): it was running already, or it carries
  // on a task. New, Started and Resumed said what the state column says, so they are gone. Only while the task is open,
  // and "running already" only beside its Agent: on a closed or deleted task it read as the task's state.
  const fromBefore = (wake === "active" && agent) || wake === "continuation";
  const badge = !carriedOver && !covered && !closed && !handoff.ended && fromBefore ? t(`assistant-tasks.handoff_wake_${wake}`) : undefined;
  const hasRolePipeline = Boolean(rolesEnabled && todoItem?.role_pipeline);
  const open = () => {
    if (hasRolePipeline && todo) openTask(todo);
    else if (agent) openAgent(agent.mid, agent.sid);
    else if (covered && coveredTargetId) openTask(coveredTargetId);
    else if (todo) openTask(todo);
  };
  const state = session ? stateOf(session) : undefined;
  const reason = todoItem?.view?.reason;
  const queued = reason === "queued";
  const placement = handoff.placementWait;
  // a turn the model service cut off, while the task is open: the card says so with why (the row in Needs you continues it)
  const cut = !closed ? interruption(session) : undefined;
  const phone = useMedia(PHONE);
  const narrowPhase = !session && todoItem ? narrowPhaseLook(todoItem) : undefined;
  const fallbackAt = (session || closed || linkedAgent?.released_at || narrowPhase)
    ? [todoItem?.done_at, linkedAgent?.released_at, narrowPhase?.since, todoItem?.updated_at, linkedAgent?.linked_at]
      .find((ts): ts is string => Boolean(ts && Number.isFinite(Date.parse(ts))))
    : undefined;
  const active = lastActive(session, Date.now(), phone) ?? (fallbackAt ? lastActive({ updated_at: fallbackAt }, Date.now(), phone) : undefined);
  // A progress row (P6 Q3, the owner 2026-12-06): the state's mark, the title, a second line saying when it last moved
  // or what holds it, the state word in a right-hand column and a fixed end slot (task-cards.md §3.2, D1)
  const doneMark = <StatusMark state="done" size="sm" label={false} />;
  const quietMark = <StatusMark state="idle" size="sm" label={false} />;
  const errorMark = <StatusMark state="error" size="sm" label={false} />;
  let mark = quietMark;
  let word: string | undefined;
  let wordState: string | undefined;
  let wordTone = "text-ink-2";
  let sub: React.ReactNode = null;
  let finished = false;
  if (carriedOver) {
    word = todoItem && handoff.taskStatus ? todoStatusLabel(todoItem, handoff.taskStatus) : handoff.ended ? t("assistant-tasks.handoff_gone") : undefined;
    wordState = handoff.taskStatus;
  } else if (agent) {
    const time = active ?? t("assistant-tasks.handoff_not_active");
    if (cut) {
      mark = errorMark;
      word = TODO_STATUS_INFO.interrupted.label;
      wordTone = "font-medium text-red";
      sub = <span data-handoff-interrupted className="min-w-0 truncate text-red">{cut.reason}</span>;
    } else if (closed && todoItem) {
      // a closed task says how it closed (Accepted, Cancelled…), as its row in the task list does, whatever its Agent does now
      mark = doneMark;
      word = todoStatusLabel(todoItem, "done");
      wordState = "done";
      finished = true;
      sub = <span className="min-w-0 truncate">{time}</span>;
    } else if (state) {
      mark = <StatusMark state={state} size="sm" label={false} />;
      word = stateName(state);
      wordState = state;
      if (state === "needs_you") wordTone = "font-medium text-status-needs-ink";
      sub = <span className="min-w-0 truncate">{time}</span>;
    } else if (narrowPhase) {
      mark = <StatusMark state={narrowPhase.mark} size="sm" label={false} />;
      word = narrowPhase.word;
      wordState = narrowPhase.wordState;
      if (narrowPhase.tone) wordTone = narrowPhase.tone;
      sub = active ? <span className="min-w-0 truncate">{active}</span> : null;
    } else {
      // linked, its session not in yet: the state column says what the "Started" chip used to (D1, "Starting")
      word = t("assistant-tasks.starting_agent");
      wordState = "starting";
      sub = active ? <span className="min-w-0 truncate">{active}</span> : null;
    }
  } else if (covered) {
    sub = (
      <span data-handoff-state="covered" className="min-w-0 truncate">
        {handoff.skipped && !coveredTargetId && !coveredTargetTitle
          ? t("assistant-tasks.handoff_skipped")
          : coveredTargetTitle
            ? t("assistant-tasks.handoff_covered_by", { title: coveredTargetTitle })
            : t("assistant-tasks.handoff_covered")}
      </span>
    );
    mark = doneMark;
  } else if (failure) {
    mark = errorMark;
    word = stateName("failed");
    wordTone = "font-medium text-red";
    sub = <span data-handoff-failure className="min-w-0 break-words text-red">{startFailureCardLine(failure, interactive)}</span>;
  } else if (todoItem && failedToStart(todoItem)) {
    mark = errorMark;
    word = stateName("failed");
    wordState = "failed";
    wordTone = "font-medium text-red";
    sub = active ? <span className="min-w-0 truncate">{active}</span> : null;
  } else if (handoff.ended) {
    // Narrow Core task summaries omit `agents`; a closed summary row without an attached agent in memory must not claim
    // "Closed before an Agent started" when the task completed normally — show its closed outcome instead.
    if (todoItem && todoItem.phase !== undefined && todoItem.agents === undefined) {
      mark = doneMark;
      word = todoStatusLabel(todoItem, "done");
      wordState = "done";
      finished = true;
      sub = active ? <span className="min-w-0 truncate">{active}</span> : null;
    } else {
      sub = <span className="min-w-0 truncate text-ink-3">{todo ? t("assistant-tasks.handoff_closed") : t("assistant-tasks.handoff_gone")}</span>;
    }
  } else if (handoff.checking) {
    // its own read is on the way: no claim yet
  } else if (handoff.waitingPrerequisites) {
    word = waitName("prerequisite");
    wordState = "waiting_prerequisites";
    sub = handoff.waitingPrerequisiteLine ? (
      <span data-handoff-prerequisites title={handoff.waitingPrerequisiteTitles} className="min-w-0 truncate">
        {handoff.waitingPrerequisiteLine}
      </span>
    ) : null;
  } else if (handoff.startingFromQueue && !placement) {
    word = t("assistant-tasks.starting_agent");
    wordState = "starting";
  } else if (queued || placement) {
    word = queued ? stateName("queued") : undefined;
    wordState = queued ? "queued" : undefined;
    sub = placement ? <span className="min-w-0 break-words">{placement}</span> : null;
  } else if (narrowPhase) {
    mark = <StatusMark state={narrowPhase.mark} size="sm" label={false} />;
    word = narrowPhase.word;
    wordState = narrowPhase.wordState;
    if (narrowPhase.tone) wordTone = narrowPhase.tone;
    sub = active ? <span className="min-w-0 truncate">{active}</span> : null;
  } else {
    word = reason === "rest" ? stateName("not_started") : t("assistant-tasks.starting_agent");
    wordState = reason === "rest" ? "not_started" : "starting";
  }
  const body = (
    <RoleActivityContent title={title} mark={<>{rpgIcons && !covered && <rpgIcons.RpgRoleIcon role={rpgIcons.sessionRpgRole(session)} size={22} />}<span data-handoff-mark className="flex size-5 shrink-0 items-center justify-center">{mark}</span></>}
      badge={badge && <span data-handoff-wake={wake} className="shrink-0 rounded-chip bg-field px-1.5 py-px text-submeta font-medium whitespace-nowrap text-ink-2">{badge}</span>}
      chip={binding && <span data-handoff-binding data-role-activity-binding={rolesEnabled || undefined} title={binding} className={ROLE_ACTIVITY_CHIP}>{binding}</span>}
      meta={(carriedOver || !result) && sub}
      extra={(handoff.quotaNote || hasRolePipeline) && (
        <>
          {handoff.quotaNote && <span className="break-words text-label text-ink-2">{handoff.quotaNote}</span>}
          {hasRolePipeline && todoItem && (
            <Suspense fallback={null}>
              <LazyPipelineLaunchReceipt todo={todoItem} />
            </Suspense>
          )}
        </>
      )}
      status={word && <span data-handoff-state={wordState} className={cx("max-w-[40%] shrink-0 truncate text-label", wordTone)}>{word}</span>}
      trailing={interactive && (
        <span data-handoff-slot className="flex size-5 shrink-0 items-center justify-center">
          <Icon name={finished ? "check" : "chevronRight"} size={14} stroke={2.2} className={finished ? "text-green" : "text-ink-3 transition-colors group-hover:text-ink"} />
        </span>
      )} />
  );
  // one row: in a group's card a hairline between rows (HandoffGroup.tsx); alone, the same row in a card of its own
  const look = cx(
    ROLE_ACTIVITY_ROW,
    !row && ROLE_ACTIVITY_SURFACE,
  );
  const data = {
    "data-handoff-card": agent ? `${agent.mid}/${agent.sid}` : todo ? `todo:${todo}` : handoff.key,
    "data-role-activity-card": rolesEnabled || undefined,
  };
  if (!interactive) return <div {...data} className={look}>{body}</div>;
  const card = (
    // opens the linked Agent session or task from its chat hand-off card
    <button
      type="button"
      {...data}
      title={agent ? `${agentTitle || title} · ${shortSessionId(agent.sid)}` : title}
      onClick={open}
      className={cx(look, result && "shadow-none", row ? "group focus-visible:outline-none focus-visible:bg-hover" : "group focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink focus-visible:ring-offset-2 focus-visible:ring-offset-canvas")}
    >
      {body}
    </button>
  );
  if (!result || !todoItem) return card;
  return (
    <div data-task-result-surface="card" className={row ? "min-w-0" : "min-w-0 rounded-card bg-surface shadow-card"}>
      {card}
      <div className="px-3.5 pb-2.5 pl-11">
        <Suspense fallback={result.reason && <span className="text-label text-ink-2">{result.reason}</span>}>
          <LazyTaskResultStatus todo={todoItem} />
        </Suspense>
      </div>
    </div>
  );
}
