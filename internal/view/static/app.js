"use strict";

const shell = () => document.querySelector("[data-shell]");
const toasts = document.querySelector("[data-toasts]");
const status = document.querySelector("[data-status]");
const alert = document.querySelector("[data-alert]");
let navigation;
let saving = false;
let pendingHistory;

function notify(kind, message, toast) {
  for (const existing of [...toasts.children]) {
    if (existing !== toast) existing.remove();
  }
  if (!toast) {
    toast = document.createElement("div");
    toast.className = "toast";
    toasts.append(toast);
  }
  toast.dataset.kind = kind;
  const icon = document.createElement("span");
  icon.className = "toast-icon";
  icon.setAttribute("aria-hidden", "true");
  icon.textContent = { pending: "", success: "✓", error: "!" }[kind];
  const copy = document.createElement("span");
  copy.textContent = message;
  const close = document.createElement("button");
  close.type = "button";
  close.setAttribute("aria-label", "Dismiss notification");
  close.textContent = "×";
  close.addEventListener("click", () => toast.remove());
  toast.replaceChildren(icon, copy, close);

  status.textContent = kind === "error" ? "" : message;
  alert.textContent = kind === "error" ? message : "";
  if (kind === "success") {
    window.setTimeout(() => {
      if (!toast.matches(":hover, :focus-within")) toast.remove();
    }, 6500);
  }
  return toast;
}

function togglePassword(button, visible) {
  const input = document.getElementById(button.getAttribute("aria-controls"));
  input.type = visible ? "text" : "password";
  const action = visible ? "Hide" : "Show";
  button.textContent = action;
  button.setAttribute("aria-label", action + " " + button.dataset.fieldLabel);
}

function enhance(root) {
  for (const button of root.querySelectorAll("[data-password-toggle]")) button.hidden = false;
}

function hidePasswords(root) {
  for (const button of root.querySelectorAll("[data-password-toggle]")) togglePassword(button, false);
}

function showSkeleton(url) {
  const slot = shell().querySelector("[data-content-slot]");
  const content = slot.querySelector("[data-content]");
  const skeleton = document.getElementById("page-skeleton").content.firstElementChild.cloneNode(true);
  if (url.pathname === "/") skeleton.dataset.layout = "dashboard";
  slot.setAttribute("aria-busy", "true");
  content.hidden = true;
  slot.append(skeleton);
  return () => {
    skeleton.remove();
    content.hidden = false;
    slot.removeAttribute("aria-busy");
  };
}

async function fetchScreen(url, options) {
  const response = await fetch(url, {
    mode: "same-origin",
    credentials: "same-origin",
    headers: { Accept: "text/html" },
    ...options,
  });
  const html = new DOMParser().parseFromString(await response.text(), "text/html");
  return {
    root: html.querySelector("[data-shell]"),
    url: new URL(response.url),
    title: html.title,
    notice: html.querySelector("[data-flash]")?.textContent.trim(),
    issue: html.querySelector(".error")?.textContent.trim(),
    ok: response.ok,
  };
}

function render(screen, replace) {
  if (screen.notice) {
    screen.root.querySelector("[data-flash]").remove();
    for (const key of ["saved", "changed", "moved"]) screen.url.searchParams.delete(key);
  }
  shell().replaceWith(screen.root);
  document.title = screen.title;
  enhance(screen.root);
  if (screen.url.href !== location.href) {
    if (replace) history.replaceState(null, "", screen.url);
    else history.pushState(null, "", screen.url);
  }
  window.scrollTo(0, 0);
  const focus = screen.root.querySelector("[autofocus]")
    || screen.root.querySelector(".auth-card h1, .page-head h1")
    || screen.root.querySelector("main");
  const needsTabIndex = focus.tabIndex < 0;
  if (needsTabIndex) focus.setAttribute("tabindex", "-1");
  focus.focus({ preventScroll: true });
  if (needsTabIndex) focus.removeAttribute("tabindex");
}

function dismissPending(toast) {
  toast?.remove();
  if (!toast || !toasts.querySelector('[data-kind="pending"]')) status.textContent = "";
}

async function navigate(url, { pop = false, filter = false } = {}) {
  navigation?.controller.abort();
  navigation?.stopLoading();
  const controller = new AbortController();
  const stopLoading = showSkeleton(url);
  navigation = { controller, stopLoading };
  toasts.querySelector('[data-kind="error"]')?.remove();
  alert.textContent = "";
  const toast = filter ? notify("pending", "Applying filters…") : null;

  try {
    const screen = await fetchScreen(url, { signal: controller.signal });
    if (controller.signal.aborted) return;
    if (!screen.root) throw new Error("Page response was incomplete.");
    if (screen.ok || !filter || pop) render(screen, pop);
    if (!screen.ok) {
      if (filter) notify("error", screen.issue || "The filters could not be applied.", toast);
      else status.textContent = screen.title;
    } else if (filter) {
      notify("success", "Filters applied.", toast);
    } else if (screen.notice) {
      notify("success", screen.notice);
    }
  } catch {
    if (controller.signal.aborted) return;
    if (pop) {
      // History has already moved. Let the browser render the correct URL.
      location.reload();
      return;
    }
    notify("error", "The page could not be loaded. Please try again.", toast);
  } finally {
    if (navigation?.controller === controller) {
      stopLoading();
      navigation = undefined;
    }
    if (toast?.dataset.kind === "pending") dismissPending(toast);
  }
}

async function submit(form, url, body, button) {
  saving = true;
  hidePasswords(form);
  const controls = [...form.querySelectorAll('button[type="submit"]:enabled')];
  controls.forEach(control => { control.disabled = true; });
  form.setAttribute("aria-busy", "true");
  const toast = notify("pending", button?.dataset.pending || form.dataset.pending || "Saving…");

  try {
    const screen = await fetchScreen(url, { method: "POST", body });
    if (!screen.ok) {
      const message = screen.issue || "The action could not be completed.";
      form.closest("[data-content]")?.querySelector(".error")?.remove();
      notify("error", message, toast);
      return;
    }
    if (!screen.root) throw new Error("Action response was incomplete.");

    const onAuthPage = screen.url.pathname === "/login" || screen.url.pathname === "/password";
    if (onAuthPage && !["/login", "/logout"].includes(url.pathname) && !screen.notice) {
      const message = screen.url.pathname === "/password"
        ? "Update your password before continuing."
        : "Your session ended. Sign in and try again.";
      if (!pendingHistory) render(screen, true);
      notify("error", message, toast);
      return;
    }
    if (!pendingHistory) {
      const replacesAuthPage = ["/login", "/logout", "/password"].includes(url.pathname) || onAuthPage;
      render(screen, replacesAuthPage);
    }
    const success = button?.dataset.success || form.dataset.success || screen.notice || "Saved successfully.";
    notify("success", screen.notice && onAuthPage ? screen.notice : success, toast);
  } catch {
    notify("error", "The result could not be confirmed. Check the current record before trying again.", toast);
  } finally {
    form.removeAttribute("aria-busy");
    controls.forEach(control => { control.disabled = false; });
    if (shell().contains(button) && document.activeElement === document.body) button.focus();
    saving = false;
    if (pendingHistory) {
      const destination = pendingHistory;
      pendingHistory = undefined;
      void navigate(destination, { pop: true });
    }
  }
}

document.addEventListener("click", event => {
  const toggle = event.target.closest("[data-password-toggle]");
  if (toggle) {
    const input = document.getElementById(toggle.getAttribute("aria-controls"));
    togglePassword(toggle, input.type === "password");
    return;
  }
  const link = event.target.closest("[data-shell] a[href]");
  if (!link || event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey
    || event.shiftKey || event.altKey || link.target || link.hasAttribute("download")) return;
  const url = new URL(link.href);
  if (url.origin !== location.origin || url.hash) return;
  event.preventDefault();
  if (!saving) void navigate(url);
});

document.addEventListener("submit", event => {
  const form = event.target;
  if (event.defaultPrevented || !shell().contains(form) || form.target) return;
  const url = new URL(form.action);
  if (url.origin !== location.origin) return;
  event.preventDefault();
  if (saving || navigation) return;
  const body = new URLSearchParams(new FormData(form, event.submitter));
  if (form.method === "post") {
    void submit(form, url, body, event.submitter);
  } else {
    url.search = body.toString();
    void navigate(url, { filter: true });
  }
});

window.addEventListener("popstate", () => {
  const destination = new URL(location.href);
  if (saving) pendingHistory = destination;
  else void navigate(destination, { pop: true });
});
window.addEventListener("pagehide", () => hidePasswords(shell()));
enhance(shell());
