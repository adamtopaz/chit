// A minimal service worker, so the app can be installed. It caches nothing:
// chit is only useful online, and stale code would be worse than none.
self.addEventListener("install", () => self.skipWaiting());
self.addEventListener("activate", (e) => e.waitUntil(self.clients.claim()));
