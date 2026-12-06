// Shared by the logger and its service worker.
const tripQueue = (() => {
  let database;
  const open = () => {
    database ??= new Promise((resolve, reject) => {
      const request = indexedDB.open("momo-trips", 1);
      request.onupgradeneeded = () => request.result.createObjectStore("pending", { keyPath: "client_id" });
      request.onsuccess = () => resolve(request.result);
      request.onerror = () => reject(request.error);
    }).catch((error) => {
      database = undefined;
      throw error;
    });
    return database;
  };

  const use = async (mode, action) => {
    const db = await open();
    return new Promise((resolve, reject) => {
      const transaction = db.transaction("pending", mode, { durability: "strict" });
      const request = action(transaction.objectStore("pending"));
      transaction.oncomplete = () => resolve(request.result);
      transaction.onabort = () => reject(transaction.error);
    });
  };
  const add = (item) => use("readwrite", (store) => store.add(item));
  const pending = async (account) => {
    const items = await use("readonly", (store) => store.getAll());
    return items.filter((item) => item.account_id === account)
      .sort((a, b) => a.occurred_at.localeCompare(b.occurred_at));
  };

  const send = async (item) => {
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), 12000);
    try {
      const response = await fetch("/api/v1/trips", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(item),
        signal: controller.signal,
        redirect: "error",
      });
      if (response.status === 201 || response.status === 204) return { status: "saved" };
      if (response.status === 401 || response.status === 403) return { status: "signin" };
      if (response.status === 429) {
        const seconds = Number(response.headers.get("Retry-After")) || 60;
        return { status: "retry", retryAt: Date.now() + seconds * 1000 };
      }
      return { status: response.status >= 500 ? "retry" : "rejected" };
    } catch {
      return { status: "retry" };
    } finally {
      clearTimeout(timeout);
    }
  };

  const sync = async (account) => {
    let sent = 0;
    let result = { status: "saved" };
    for (const item of await pending(account)) {
      result = await send(item);
      if (result.status !== "saved") break;
      await use("readwrite", (store) => store.delete(item.client_id));
      sent++;
    }
    return { ...result, sent };
  };

  return { add, pending, sync, open, syncTag: "momo-trips:" };
})();
