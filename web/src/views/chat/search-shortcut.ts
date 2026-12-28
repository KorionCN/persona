/** Cmd+F (Mac) / Ctrl+F opens Search in chat while the chat is on screen: not behind the terminal view or another dialog.
 *  ChatView listens only while the panel is closed, so a second press reaches the browser's own find. */
export function listenForSearch(scroller: () => HTMLElement | null, open: () => void, signal: AbortSignal) {
  if (signal.aborted) return;
  window.addEventListener("keydown", (e) => {
    if (e.defaultPrevented || e.key.toLowerCase() !== "f" || e.shiftKey || e.altKey || e.metaKey === e.ctrlKey) return;
    if (e.metaKey !== /Mac|iPhone|iPad/.test(navigator.platform)) return;
    if (!scroller()?.offsetParent) return;
    if (document.querySelector('[role="dialog"][aria-modal="true"]') || (e.target instanceof Element && e.target.closest(".xterm"))) return;
    e.preventDefault();
    open();
  }, { signal });
}
