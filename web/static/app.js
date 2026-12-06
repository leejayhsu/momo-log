(() => {
  const scrollKey = "momo-page-scroll";
  const isStandalone = window.matchMedia("(display-mode: standalone)").matches || window.navigator.standalone === true;
  let switchLabel;
  const haptic = () => {
    if (!isStandalone) return;
    if (typeof navigator.vibrate === "function") {
      navigator.vibrate(35);
      return;
    }

    if (!switchLabel) {
      const switchID = "momo-haptic-switch";
      const input = document.createElement("input");
      input.type = "checkbox";
      input.id = switchID;
      input.setAttribute("switch", "");
      input.setAttribute("aria-hidden", "true");
      input.tabIndex = -1;
      input.style.cssText = "position:fixed;left:-9999px;width:1px;height:1px;opacity:0;pointer-events:none";

      switchLabel = document.createElement("label");
      switchLabel.htmlFor = switchID;
      switchLabel.setAttribute("aria-hidden", "true");
      switchLabel.style.cssText = "position:fixed;left:-9999px;width:1px;height:1px;overflow:hidden";
      document.body.append(input, switchLabel);
    }
    switchLabel.click();
  };
  const url = new URL(window.location.href);
  if (url.searchParams.has("recorded")) {
    url.searchParams.delete("recorded");
    history.replaceState(history.state, "", url.pathname + url.search + url.hash);
  }

  const savedScroll = sessionStorage.getItem(scrollKey);
  if (savedScroll !== null) {
    history.scrollRestoration = "manual";
    window.scrollTo(0, Number(savedScroll));
    sessionStorage.removeItem(scrollKey);
    window.addEventListener("load", () => { history.scrollRestoration = "auto"; }, { once: true });
  }

  document.querySelectorAll('.trip-actions form[action="/trips"]').forEach((form) => {
    form.addEventListener("submit", () => sessionStorage.setItem(scrollKey, String(window.scrollY)));
  });

  document.addEventListener("click", (event) => {
    if (event.target.closest('.trip-actions form[action="/trips"] button[type="submit"], .delete-trip-trigger, [data-delete-trip]')) haptic();
  });
})();

(() => {
  const accountKey = "momo-offline-account";
  const readAccount = () => {
    try { return localStorage.getItem(accountKey); } catch { return null; }
  };
  const rememberAccount = (account) => {
    try {
      if (account === null) localStorage.removeItem(accountKey);
      else localStorage.setItem(accountKey, account);
    } catch {
      // The current page can still save trips if IndexedDB is available.
    }
  };

  const offlineLink = document.querySelector("[data-offline-link]");
  if (offlineLink && readAccount() !== null) offlineLink.hidden = false;
  let signedOut = false;
  document.querySelectorAll('form[action="/logout"]').forEach((form) => {
    form.addEventListener("submit", () => {
      signedOut = true;
      rememberAccount(null);
    });
  });

  const actions = document.querySelector("[data-trip-account]");
  if (!actions) return;
  const onlinePage = actions.dataset.tripAccount !== "";
  const account = onlinePage ? actions.dataset.tripAccount : readAccount();
  const status = document.querySelector("[data-trip-status]");
  const signin = document.querySelector("[data-trip-signin]");
  if (account === null) {
    status.textContent = "Open Momo and sign in online once to enable offline logging.";
    signin.textContent = "Sign in";
    signin.hidden = false;
    return;
  }

  if (!window.isSecureContext || typeof indexedDB === "undefined") {
    if (!onlinePage) status.textContent = "Offline logging isn't available in this browser.";
    return;
  }
  if (onlinePage) rememberAccount(account);
  const supportsBackgroundSync = "ServiceWorkerRegistration" in window &&
    "sync" in ServiceWorkerRegistration.prototype;
  if ("serviceWorker" in navigator) navigator.serviceWorker.register("/sw.js").catch(() => {});

  let running = false;
  let retryAt = 0;
  let saveError = false;
  const refreshHistory = async () => {
    const history = document.querySelector(".home-grid");
    if (!history) return;
    try {
      const response = await fetch("/", { redirect: "error" });
      if (!response.ok) return;
      const page = new DOMParser().parseFromString(await response.text(), "text/html");
      const updated = page.querySelector(".home-grid");
      if (updated) history.replaceWith(updated);
    } catch {
      // Trips are already saved; only the history is stale.
    }
  };
  const showResult = async (result) => {
    const count = (await tripQueue.pending(account)).length;
    signin.hidden = result.status !== "signin" || !count;
    if (!saveError) {
      if (count) {
        const pending = `${count} ${count === 1 ? "trip" : "trips"} saved on this device.`;
        const message = {
          signin: "Sign in again to sync.",
          rejected: "The server couldn't accept a trip.",
          saved: "Sync pending.",
          retry: supportsBackgroundSync ? "Waiting to sync." : "Reopen Momo when you're back online to sync.",
        }[result.status];
        status.textContent = `${pending} ${message}`;
      } else if (result.sent) {
        status.textContent = "All trips synced.";
      }
    }
    if (result.sent) void refreshHistory();
  };
  const requestBackgroundSync = () => {
    if (!supportsBackgroundSync) return;
    navigator.serviceWorker.ready.then((registration) =>
      registration.sync.register(tripQueue.syncTag + account)).catch(() => {});
  };
  const trySync = async () => {
    if (signedOut || running || Date.now() < retryAt) return;
    running = true;
    try {
      if (!navigator.onLine) {
        if ((await tripQueue.pending(account)).length) {
          await showResult({ status: "retry" });
          requestBackgroundSync();
        }
        return;
      }
      const result = await tripQueue.sync(account);
      retryAt = result.retryAt || 0;
      await showResult(result);
      if (result.status === "retry" && !retryAt) requestBackgroundSync();
    } catch {
      if (!onlinePage) status.textContent = "Couldn't read trips saved on this device.";
    } finally {
      running = false;
    }
  };

  const initialize = async () => {
    try {
      await tripQueue.open();
    } catch {
      if (!onlinePage) status.textContent = "This browser couldn't open its offline storage.";
      return;
    }

    actions.querySelectorAll("form").forEach((form) => {
      const button = form.querySelector("button");
      button.disabled = false;
      form.addEventListener("submit", async (event) => {
        event.preventDefault();
        const occurredAt = new Date().toISOString();
        const bytes = crypto.getRandomValues(new Uint8Array(16));
        const clientID = btoa(String.fromCharCode(...bytes)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
        button.disabled = true;
        try {
          await tripQueue.add({
            client_id: clientID, occurred_at: occurredAt, account_id: account,
            has_poo: form.elements.has_poo.value === "true",
          });
          saveError = false;
          // Hand off as soon as the write commits: a phone may lock before
          // we learn whether its connection is healthy enough to upload.
          requestBackgroundSync();
          status.textContent = supportsBackgroundSync
            ? "Trip saved on this device."
            : "Trip saved on this device. If it doesn't sync now, reopen Momo when you're back online.";
          void trySync();
        } catch {
          saveError = true;
          status.textContent = "Couldn't save this trip on the device. Please try again.";
        } finally {
          button.disabled = false;
        }
      });
    });
    window.addEventListener("online", trySync);
    window.addEventListener("pageshow", trySync);
    document.addEventListener("visibilitychange", () => {
      if (!document.hidden) void trySync();
    });
    if ("serviceWorker" in navigator) {
      navigator.serviceWorker.addEventListener("message", (event) => {
        if (event.data?.type === "trip-sync" && event.data.account === account) {
          retryAt = Math.max(retryAt, event.data.result.retryAt || 0);
          void showResult(event.data.result).catch(() => {});
        }
      });
    }
    setInterval(() => { if (!document.hidden) void trySync(); }, 30000);
    void trySync();
  };
  void initialize();
})();

(() => {
  const login = document.querySelector("[data-passkey-login]");
  const register = document.querySelector("[data-passkey-register]");
  if (!login && !register) return;

  const root = login || register;
  const button = root.querySelector("[data-passkey-submit]");
  const error = root.querySelector("[data-passkey-error]");
  const decode = (value) => {
    const padding = "=".repeat((4 - value.length % 4) % 4);
    const raw = atob((value + padding).replace(/-/g, "+").replace(/_/g, "/"));
    return Uint8Array.from(raw, (character) => character.charCodeAt(0));
  };
  const encode = (value) => {
    let raw = "";
    for (const byte of new Uint8Array(value)) raw += String.fromCharCode(byte);
    return btoa(raw).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  };
  const creationOptions = (options) => {
    const publicKey = options.publicKey;
    publicKey.challenge = decode(publicKey.challenge);
    publicKey.user.id = decode(publicKey.user.id);
    publicKey.excludeCredentials = (publicKey.excludeCredentials || []).map((item) => ({ ...item, id: decode(item.id) }));
    return publicKey;
  };
  const requestOptions = (options) => {
    const publicKey = options.publicKey;
    publicKey.challenge = decode(publicKey.challenge);
    publicKey.allowCredentials = (publicKey.allowCredentials || []).map((item) => ({ ...item, id: decode(item.id) }));
    return publicKey;
  };
  const credentialJSON = (credential) => {
    const response = {
      clientDataJSON: encode(credential.response.clientDataJSON),
    };
    if (credential.response.attestationObject) {
      response.attestationObject = encode(credential.response.attestationObject);
      response.transports = credential.response.getTransports?.() || [];
    } else {
      response.authenticatorData = encode(credential.response.authenticatorData);
      response.signature = encode(credential.response.signature);
      response.userHandle = credential.response.userHandle ? encode(credential.response.userHandle) : null;
    }
    return {
      id: credential.id,
      rawId: encode(credential.rawId),
      type: credential.type,
      authenticatorAttachment: credential.authenticatorAttachment,
      clientExtensionResults: credential.getClientExtensionResults(),
      response,
    };
  };
  const post = async (url, body) => {
    const response = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const result = await response.json();
    if (!response.ok) throw new Error(result.error?.message || "Passkey request failed.");
    return result;
  };
  const run = async () => {
    error.hidden = true;
    button.disabled = true;
    try {
      if (!window.isSecureContext || !navigator.credentials || !window.PublicKeyCredential) {
        throw new Error("Passkeys require HTTPS, or localhost during development.");
      }
      if (register) {
        const username = register.elements.username.value.trim();
        const options = await post("/auth/register/begin", { username });
        const credential = await navigator.credentials.create({ publicKey: creationOptions(options) });
        const result = await post("/auth/register/finish", credentialJSON(credential));
        window.location.assign(result.redirect);
      } else {
        const options = await post("/auth/login/begin");
        const credential = await navigator.credentials.get({ publicKey: requestOptions(options) });
        const result = await post("/auth/login/finish", credentialJSON(credential));
        window.location.assign(result.redirect);
      }
    } catch (cause) {
      error.textContent = cause.name === "NotAllowedError" ? "Passkey request canceled or timed out." : cause.message;
      error.hidden = false;
      button.disabled = false;
    }
  };
  if (register) register.addEventListener("submit", (event) => { event.preventDefault(); run(); });
  else button.addEventListener("click", run);
})();

(() => {
  document.addEventListener("click", async (event) => {
    const action = event.target.closest("[data-delete-trip]");
    if (!action) return;

    const dialog = action.closest("[data-tui-dialog-content]");
    const error = dialog.querySelector("[data-delete-trip-error]");
    action.disabled = true;
    error.hidden = true;
    try {
      const response = await fetch(`/api/v1/trips/${action.dataset.deleteTrip}`, { method: "DELETE" });
      if (!response.ok) throw new Error("delete failed");
      sessionStorage.setItem("momo-page-scroll", String(window.scrollY));
      window.location.assign("/");
    } catch {
      error.hidden = false;
      action.disabled = false;
    }
  });
})();

(() => {
  const panel = document.querySelector("[data-push-panel]");
  if (!panel) return;

  const status = panel.querySelector("[data-push-status]");
  const toggle = panel.querySelector("[data-push-toggle]");
  const toggleInput = toggle.nextElementSibling;
  const isIOS = /iPhone|iPad|iPod/.test(navigator.userAgent) ||
    (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);

  const setDisabled = (disabled) => {
    toggle.toggleAttribute("data-disabled", disabled);
    toggle.setAttribute("aria-disabled", String(disabled));
    toggle.tabIndex = disabled ? -1 : 0;
    toggleInput.disabled = disabled;
  };

  const setChecked = (checked) => {
    toggleInput.checked = checked;
    toggleInput.dispatchEvent(new Event("change", { bubbles: true }));
  };

  panel.hidden = false;
  if (!isIOS) {
    status.textContent = "Notifications are currently available when Momo is installed on an iPhone.";
    toggle.hidden = true;
    return;
  }
  if (!("serviceWorker" in navigator) || !("PushManager" in window) || !("Notification" in window)) {
    status.textContent = "Notifications require iOS 16.4 or later.";
    toggle.hidden = true;
    return;
  }
  if (!window.navigator.standalone) {
    status.textContent = "Add Momo to your Home Screen, then open it there to enable notifications.";
    toggle.hidden = true;
    return;
  }

  let registration;
  let subscription;

  const showSubscription = () => {
    const enabled = Boolean(subscription);
    status.textContent = enabled
      ? "This iPhone will be alerted when a trip is logged."
      : "Get an alert whenever someone logs a trip.";
    setChecked(enabled);
    setDisabled(false);
  };

  const decodeKey = (value) => {
    const padding = "=".repeat((4 - value.length % 4) % 4);
    const raw = atob((value + padding).replace(/-/g, "+").replace(/_/g, "/"));
    return Uint8Array.from(raw, (character) => character.charCodeAt(0));
  };

  const initialize = async () => {
    try {
      registration = await navigator.serviceWorker.register("/sw.js");
      subscription = await registration.pushManager.getSubscription();
      showSubscription();
    } catch {
      status.textContent = "Notifications could not be initialized. Reload and try again.";
      toggle.hidden = true;
    }
  };

  toggle.addEventListener("switch-change", async (event) => {
    event.preventDefault();
    setDisabled(true);
    try {
      if (subscription) {
        const endpoint = subscription.endpoint;
        const response = await fetch("/api/v1/push-subscriptions", {
          method: "DELETE",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ endpoint }),
        });
        if (!response.ok) throw new Error("unsubscribe failed");
        await subscription.unsubscribe();
        subscription = null;
      } else {
        const permission = await Notification.requestPermission();
        if (permission !== "granted") {
          status.textContent = permission === "denied"
            ? "Notifications are blocked in iPhone Settings."
            : "Notification permission was not granted.";
          setDisabled(false);
          return;
        }
        const configResponse = await fetch("/api/v1/push-config");
        if (!configResponse.ok) throw new Error("config failed");
        const config = await configResponse.json();
        subscription = await registration.pushManager.subscribe({
          userVisibleOnly: true,
          applicationServerKey: decodeKey(config.public_key),
        });
        const response = await fetch("/api/v1/push-subscriptions", {
          method: "POST",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify(subscription),
        });
        if (!response.ok) {
          await subscription.unsubscribe();
          subscription = null;
          throw new Error("subscribe failed");
        }
      }
      showSubscription();
    } catch {
      status.textContent = "Could not update notifications. Please try again.";
      setDisabled(false);
    }
  });

  initialize();
})();
