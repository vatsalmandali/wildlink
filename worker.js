// The landing page's one moving part: GIF search for every copy of Wild Link.
//
// Everything else on link.wildchildstudios.com is a plain file in site/. This answers
// /gif/trending and /gif/search?q=... by asking GIPHY with the key kept here as the
// secret GIPHY_KEY, so the key is in no copy of the app and nobody has to make their own:
//
//     npx wrangler secret put GIPHY_KEY
//
// One free GIPHY key allows 100 questions an hour for everyone together, so answers are
// remembered for a while and many people asking the same thing cost one question. When
// GIPHY says no (the hour's allowance is spent, or it is down) an older answer is given
// instead of an error, if there is one.

const FRESH = { trending: 10 * 60, search: 60 * 60 }; // seconds an answer is used without asking again
const KEEP = 24 * 60 * 60; // seconds an old answer stays around as a fallback
const LIMIT = 30;

export default {
  async fetch(request, env, ctx) {
    const url = new URL(request.url);
    if (url.pathname === "/gif/trending") return gifs("trending", "", request, url, env, ctx);
    if (url.pathname === "/gif/search") return gifs("search", url.searchParams.get("q") || "", request, url, env, ctx);
    return env.ASSETS.fetch(request);
  },
};

function answer(status, body, age) {
  const headers = { "Content-Type": "application/json; charset=utf-8", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff" };
  if (age !== undefined) headers["X-Gif-Age"] = String(age);
  return new Response(typeof body === "string" ? body : JSON.stringify(body), { status, headers });
}

async function gifs(kind, q, request, url, env, ctx) {
  if (request.method !== "GET") return answer(405, { error: "GET only" });
  // Only Wild Link asks here. Not a lock, only a sign on the door for passing crawlers.
  if (!request.headers.get("X-Wild-Link")) return answer(403, { error: "for Wild Link only" });
  q = q.trim().replace(/\s+/g, " ").toLowerCase();
  if (kind === "search" && !q) return answer(400, { error: "nothing to search for" });
  if (q.length > 80) return answer(400, { error: "too long" });

  const cache = caches.default;
  const slot = new Request(url.origin + "/gif/_kept/" + kind + "?q=" + encodeURIComponent(q));
  const kept = await cache.match(slot);
  let keptAge = -1;
  if (kept) {
    keptAge = Math.max(0, Math.round((Date.now() - Number(kept.headers.get("X-Fetched") || 0)) / 1000));
    if (keptAge < FRESH[kind]) return answer(200, await kept.text(), keptAge);
  }
  const stale = async (status, why) => (kept ? answer(200, await kept.text(), keptAge) : answer(status, { error: why }));

  if (!env.GIPHY_KEY) return stale(503, "GIF search isn't set up");
  const ask = new URL((env.GIPHY_API || "https://api.giphy.com") + "/v1/gifs/" + kind);
  ask.searchParams.set("api_key", env.GIPHY_KEY);
  ask.searchParams.set("limit", String(LIMIT));
  ask.searchParams.set("rating", "pg-13");
  if (q) ask.searchParams.set("q", q);

  let data;
  try {
    const r = await fetch(ask, { headers: { Accept: "application/json" } });
    if (r.status === 429) return stale(429, "GIF search is busy");
    if (r.status === 401 || r.status === 403) return stale(503, "GIF search isn't set up");
    if (!r.ok) return stale(502, "GIPHY answered " + r.status);
    data = (await r.json()).data;
  } catch {
    return stale(502, "couldn't reach GIPHY");
  }

  const items = [];
  for (const d of Array.isArray(data) ? data : []) {
    const im = (d && d.images) || {};
    const pick = (...names) => names.map((n) => (im[n] || {}).url).find(Boolean); // GIPHY leaves some sizes empty
    const preview = pick("fixed_width_small", "fixed_width");
    const full = pick("downsized", "downsized_medium", "original");
    if (giphyLink(preview) && giphyLink(full)) items.push({ preview, full, title: String(d.title || "").slice(0, 120) });
  }
  const body = JSON.stringify({ items });
  ctx.waitUntil(
    cache.put(slot, new Response(body, { headers: { "Content-Type": "application/json", "Cache-Control": "public, max-age=" + KEEP, "X-Fetched": String(Date.now()) } })),
  );
  return answer(200, body, 0);
}

// Only pictures that really live at GIPHY are passed on.
function giphyLink(u) {
  try {
    const h = new URL(u);
    return h.protocol === "https:" && (h.hostname === "giphy.com" || h.hostname.endsWith(".giphy.com"));
  } catch {
    return false;
  }
}
