self.addEventListener("install", (event) => {
  event.waitUntil(caches.open(offlineCache).then((cache) => cache.addAll(offlineAssets))
    .then(() => self.skipWaiting()));
});

self.addEventListener("activate", (event) => {
  event.waitUntil(caches.keys().then((keys) => Promise.all(keys
    .filter((key) => key.startsWith("momo-offline-") && key !== offlineCache)
    .map((key) => caches.delete(key)))).then(() => self.clients.claim()));
});

const home = async (request) => {
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), 2500);
  try {
    const response = await fetch(request, { signal: controller.signal });
    if (response.status < 500 && response.status !== 429) return response;
  } catch {
    // Use the logger without any server-side history.
  } finally {
    clearTimeout(timeout);
  }
  return (await caches.open(offlineCache)).match("/offline");
};

self.addEventListener("fetch", (event) => {
  const { request } = event;
  const url = new URL(request.url);
  if (request.method !== "GET" || url.origin !== self.location.origin) return;
  if (request.mode === "navigate" && url.pathname === "/") {
    event.respondWith(home(request));
  } else if (offlineAssets.includes(url.pathname)) {
    event.respondWith(caches.open(offlineCache).then(async (cache) =>
      (await cache.match(url.pathname)) || fetch(request)));
  }
});

self.addEventListener("sync", (event) => {
  if (!event.tag.startsWith(tripQueue.syncTag)) return;
  const account = event.tag.slice(tripQueue.syncTag.length);
  event.waitUntil((async () => {
    const result = await tripQueue.sync(account);
    const windows = await self.clients.matchAll({ type: "window" });
    for (const client of windows) client.postMessage({ type: "trip-sync", account, result });
    if (result.status === "retry") throw new Error("Trip sync will retry");
  })());
});

self.addEventListener("push", (event) => {
  let notification = {
    title: "Momo went outside",
    body: "A bathroom trip was logged.",
    url: "/",
  };
  if (event.data) {
    try {
      notification = { ...notification, ...event.data.json() };
    } catch {
      notification.body = event.data.text();
    }
  }
  event.waitUntil(self.registration.showNotification(notification.title, {
    body: notification.body,
    icon: "/static/icon.svg",
    badge: "/static/icon.svg",
    data: { url: notification.url },
  }));
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const target = new URL(event.notification.data?.url || "/", self.location.origin).href;
  event.waitUntil(clients.matchAll({ type: "window", includeUncontrolled: true }).then((windows) => {
    for (const windowClient of windows) {
      if (windowClient.url.startsWith(self.location.origin) && "focus" in windowClient) {
        windowClient.navigate(target);
        return windowClient.focus();
      }
    }
    return clients.openWindow(target);
  }));
});
