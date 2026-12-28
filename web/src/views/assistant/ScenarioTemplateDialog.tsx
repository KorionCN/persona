// A short configuration step before the existing TaskEditor. Reviewing hands over a Task; only that editor's Add/Run
// action can create or execute anything.
import { useEffect, useRef, useState, useSyncExternalStore } from "react";
import { api, credentialOwner, isAbort, subscribeCredentialOwner } from "../../lib/api";
import {
  defaultScenarioDraft,
  instantiateScenario,
  scenarioProblem,
  scenarioSources,
  withScenarioRepeat,
  withScenarioSource,
  type ScenarioCatalog,
  type ScenarioDefinition,
  type ScenarioDraft,
  type ScenarioSourceKey,
} from "../../lib/scenario-routines";
import { MAX_EVERY, MIN_EVERY, WORKDAYS, type Task } from "../../lib/routines";
import { t } from "../../i18n";
import { Button, Dialog } from "../../ui/atoms";
import { Disclosure } from "../../ui/Disclosure";
import { Field, inputClass, SectionTitle } from "./parts";

const HINT = "mt-1.5 px-1 text-submeta leading-relaxed text-ink-3";

function readScopeKey(owner: string, readOptions?: Parameters<typeof api>[1]): string {
  const headers: [string, string][] = [];
  if (readOptions?.headers) {
    new Headers(readOptions.headers).forEach((value, key) => headers.push([key.toLowerCase(), value]));
    headers.sort(([a], [b]) => a.localeCompare(b));
  }
  return JSON.stringify([
    owner,
    readOptions?.tokenOwner ?? "",
    readOptions?.skipManagerSelection ? 1 : 0,
    headers,
  ]);
}

export function ScenarioTemplateDialog({ template, readOptions, onClose, onReview }: {
  template: ScenarioDefinition;
  readOptions?: Parameters<typeof api>[1];
  onClose: () => void;
  onReview: (task: Task) => void;
}) {
  const owner = useSyncExternalStore(subscribeCredentialOwner, credentialOwner, credentialOwner);
  const catalogScope = readScopeKey(owner, readOptions);
  const [catalogState, setCatalogState] = useState<{
    scope: string;
    catalogs: readonly ScenarioCatalog[] | null;
    failed: boolean;
  }>(() => ({ scope: catalogScope, catalogs: null, failed: false }));
  const [draftState, setDraftState] = useState<{
    templateKey: ScenarioDefinition["key"];
    draft: ScenarioDraft;
    edited: boolean;
  }>(() => ({ templateKey: template.key, draft: defaultScenarioDraft(template.key), edited: false }));

  const mountedRef = useRef(true);
  const seqRef = useRef(0);
  const scopeRef = useRef(catalogScope);
  scopeRef.current = catalogScope;
  const readOptionsRef = useRef(readOptions);
  readOptionsRef.current = readOptions;

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      seqRef.current += 1;
    };
  }, []);

  useEffect(() => {
    const controller = new AbortController();
    const opts = readOptionsRef.current;
    const callerSignal = opts?.signal;
    const onCallerAbort = () => controller.abort();
    if (callerSignal) {
      if (callerSignal.aborted) controller.abort();
      else callerSignal.addEventListener("abort", onCallerAbort, { once: true });
    }

    const reqSeq = ++seqRef.current;
    const reqScope = catalogScope;
    const reqOwner = owner;
    const callerAuthCheck = opts?.isAuthContextCurrent;
    const isCurrent = () =>
      mountedRef.current &&
      !controller.signal.aborted &&
      seqRef.current === reqSeq &&
      scopeRef.current === reqScope &&
      credentialOwner() === reqOwner &&
      (callerAuthCheck ? callerAuthCheck() : true);

    setCatalogState({ scope: reqScope, catalogs: null, failed: false });
    api<{ catalogs?: ScenarioCatalog[] }>("/subscriptions/catalog", {
      ...opts,
      signal: controller.signal,
      isAuthContextCurrent: isCurrent,
    }).then((reply) => {
      if (isCurrent()) {
        setCatalogState({ scope: reqScope, catalogs: reply.catalogs ?? [], failed: false });
      }
    }, (err) => {
      if (isCurrent() && !isAbort(err)) {
        setCatalogState({ scope: reqScope, catalogs: [], failed: true });
      }
    });

    return () => {
      seqRef.current += 1;
      controller.abort();
      callerSignal?.removeEventListener("abort", onCallerAbort);
    };
  }, [catalogScope, owner]);

  const catalogMatched = catalogState.scope === catalogScope;
  const catalogs = catalogMatched ? catalogState.catalogs : null;
  const catalogFailed = catalogMatched && catalogState.failed;
  const edited = draftState.templateKey === template.key && draftState.edited;
  const draft = edited ? draftState.draft : defaultScenarioDraft(template.key, catalogs);

  const options = scenarioSources(template.key, catalogs);
  const selected = options.find((source) => source.key === draft.source);
  const fallbackNotice = template.key === "pr-review" && draft.source === "conversation"
    ? options.find((source) => source.key === "github")?.note
    : undefined;
  const problem = scenarioProblem(draft, catalogs);
  const edit = (next: Partial<ScenarioDraft>) => {
    setDraftState({ templateKey: template.key, draft: { ...draft, ...next }, edited: true });
  };
  const chooseSource = (source: ScenarioSourceKey) => {
    setDraftState({ templateKey: template.key, draft: withScenarioSource(draft, source), edited: true });
  };
  const chooseRepeat = (repeat: ScenarioDraft["repeat"]) => {
    setDraftState({ templateKey: template.key, draft: withScenarioRepeat(draft, repeat), edited: true });
  };
  const review = () => {
    const task = instantiateScenario(draft, catalogs);
    if (task) onReview(task);
  };

  const footer = <>
    <span className="mr-auto min-w-0 truncate text-submeta text-red">{edited && problem ? problem : ""}</span>
    <Button tone="quiet" onClick={onClose}>{t("common.cancel")}</Button>
    <Button tone="primary" disabled={!!problem} onClick={review}>{t("assistant-scenario-templates.review")}</Button>
  </>;

  return <Dialog open onClose={onClose} width={560} title={t(`assistant-scenario-templates.${template.key}_title`)} footer={footer}>
    <div className="flex flex-col gap-5">
      <p className="text-meta leading-relaxed text-ink-2">{t(`assistant-scenario-templates.${template.key}_description`)}</p>
      <div className="rounded-control bg-inset px-3 py-2 text-label leading-relaxed text-ink-2 shadow-hairline">
        {t("assistant-scenario-templates.safe_default")}
      </div>

      <section>
        <SectionTitle>{t("assistant-scenario-templates.section_source")}</SectionTitle>
        <div className="flex flex-col gap-3">
          <Field label={t("assistant-scenario-templates.source_label")}>
            <select className={inputClass} value={draft.source} onChange={(event) => chooseSource(event.target.value as ScenarioSourceKey)}>
              {options.map((source) => <option key={source.key} value={source.key}>
                {source.label}{source.available ? "" : ` · ${t("assistant-scenario-templates.unavailable")}`}
              </option>)}
            </select>
          </Field>
          <Field
            label={t("assistant-scenario-templates.scope_label")}
            note={draft.key === "pr-review" && draft.source === "github"
              ? t("assistant-scenario-templates.repository_hint")
              : t("assistant-scenario-templates.scope_hint")}
            error={edited && !!problem && (!draft.scope.trim() || draft.scope.trim().length > 500 || (draft.key === "pr-review" && draft.source === "github"))}
          >
            <input
              className={inputClass}
              value={draft.scope}
              maxLength={500}
              placeholder={draft.key === "pr-review" && draft.source === "github" ? t("assistant-scenario-templates.repository_placeholder") : undefined}
              onChange={(event) => edit({ scope: event.target.value })}
            />
          </Field>
          {catalogFailed && <p role="alert" className="text-label leading-relaxed text-orange">{t("assistant-scenario-templates.capability_check_failed")}</p>}
          {!selected?.note && fallbackNotice && <p role="status" className="rounded-control bg-inset px-3 py-2 text-label leading-relaxed text-ink-2 shadow-hairline">{fallbackNotice}</p>}
          {selected?.note && <div role="alert" className="rounded-control bg-inset px-3 py-2 shadow-hairline">
            <p className="text-label leading-relaxed text-ink-2">{selected.note}</p>
            {selected.fallback && <Button tone="quiet" className="mt-1 px-0 text-accent-ink" onClick={() => chooseSource(selected.fallback!)}>
              {t("assistant-scenario-templates.use_fallback")}
            </Button>}
          </div>}
        </div>
      </section>

      <section>
        <SectionTitle>{t("assistant-scenario-templates.section_schedule")}</SectionTitle>
        <div className="grid grid-cols-1 gap-3 rounded-card bg-inset p-3 shadow-hairline sm:grid-cols-2">
          <Field label={t("assistant-scenario-templates.schedule_kind")}>
            <select className={inputClass} value={draft.repeat} onChange={(event) => chooseRepeat(event.target.value as ScenarioDraft["repeat"])}>
              <option value="daily">{t("assistant-taskeditor.repeat_daily")}</option>
              <option value="interval">{t("assistant-taskeditor.repeat_interval")}</option>
            </select>
          </Field>
          {draft.repeat === "daily" ? <>
            <Field label={t("assistant-taskeditor.time")}>
              <input type="time" className={inputClass} value={draft.time} onChange={(event) => edit({ time: event.target.value.slice(0, 5) })} />
            </Field>
            <Field label={t("assistant-taskeditor.which_days")}>
              <select className={inputClass} value={draft.weekdays.length ? "weekdays" : "every"} onChange={(event) => edit({ weekdays: event.target.value === "weekdays" ? [...WORKDAYS] : [] })}>
                <option value="every">{t("assistant-taskeditor.every_day")}</option>
                <option value="weekdays">{t("assistant-taskeditor.weekdays")}</option>
              </select>
            </Field>
          </> : <Field label={t("assistant-scenario-templates.interval_label")} note={t("assistant-scenario-templates.interval_hint", { min: MIN_EVERY, max: MAX_EVERY })}>
            <input
              type="number"
              inputMode="numeric"
              min={MIN_EVERY}
              max={MAX_EVERY}
              step={1}
              className={inputClass}
              value={draft.every_minutes || ""}
              onChange={(event) => edit({ every_minutes: event.target.value === "" ? 0 : Number(event.target.value) })}
            />
          </Field>}
        </div>
        <p className={HINT}>{t("assistant-scenario-templates.schedule_hint")}</p>
      </section>

      <Disclosure className="rounded-card bg-inset p-3 shadow-hairline">
        <p className="text-label leading-relaxed text-ink-3">{t("assistant-scenario-templates.advanced_note")}</p>
      </Disclosure>
    </div>
  </Dialog>;
}
