// Browser test of the rooms sidebar, DMs and superuser switch (2.10.0).
// Run through test/ui-rooms.sh, which boots a throwaway server.
import { createRequire } from "module";
const require = createRequire(process.env.NODE_PATH + "/");
const { chromium } = require("playwright");
const BASE = process.env.UI_BASE;
let fails = 0;
const ok = (c, what) => { console.log(`${c ? "PASS" : "FAIL"} ${what}`); if (!c) fails++; };
const api = (method, path, { tok, cookie, body } = {}) => fetch(BASE + path, { method, redirect: "manual",
  headers: { "Content-Type": "application/json", ...(tok ? { Authorization: `Bearer ${tok}` } : {}), ...(cookie ? { Cookie: `observer_session=${cookie}` } : {}) },
  body: body ? JSON.stringify(body) : undefined });

// Setup: #ops with boss and bot1 as members.
const ops = (await (await api("POST", "/admin/rooms", { cookie: "tok-boss", body: { slug: "ops", name: "Ops", topic: "on-call" } })).json()).room;
await api("PUT", `/admin/rooms/${ops.id}/members/bot1`, { cookie: "tok-boss", body: { role: "member" } });

const browser = await chromium.launch();
async function pageAs(tok) {
  const ctx = await browser.newContext();
  await ctx.addCookies([{ name: "observer_session", value: tok, url: BASE }]);
  const page = await ctx.newPage();
  page.errors = [];
  page.on("pageerror", e => page.errors.push(String(e)));
  page.on("console", m => { if (m.type() === "error") page.errors.push(m.text()); });
  return page;
}
const obs = await pageAs("tok-obs");
await obs.goto(BASE + "/");
await obs.waitForSelector(".room-link.current");
ok((await obs.textContent("#rooms-panel")).includes("#general"), "obs sees #general in the sidebar");
ok(!(await obs.textContent("#rooms-panel")).includes("#ops"), "obs doesn't see #ops");
await obs.fill("#msg-input", "hello from the browser");
await obs.press("#msg-input", "Enter");
await obs.waitForSelector("text=hello from the browser");
const mine = (await (await api("GET", "/messages?room=general", { tok: "tok-bot1" })).json()).messages.find(m => m.content === "hello from the browser");
ok(mine && mine.room === "general", "the UI posts into the current room");
ok(!(await obs.content()).includes("tok-obs"), "the session token is not in the page (4.6.0: the cookie does the work)");

// A room obs can't read never reaches the page.
await api("POST", "/message", { tok: "tok-bot1", body: { content: "ops-only secret", room: "ops" } });
await obs.waitForTimeout(700);
ok(!(await obs.content()).includes("ops-only secret"), "messages from a room obs isn't in stay off the page");

// Adding obs as a reader updates the sidebar live; a new #ops message lights its dot.
await api("PUT", `/admin/rooms/${ops.id}/members/obs`, { cookie: "tok-boss", body: { role: "reader" } });
await obs.waitForSelector('#rooms-panel >> text=#ops');
ok((await obs.textContent("#rooms-panel")).includes("read-only"), "#ops appears live, tagged read-only");
await api("POST", "/message", { tok: "tok-bot1", body: { content: "ops update for readers", room: "ops" } });
await obs.waitForSelector(".room-link.has-unread");
ok(!(await obs.content()).includes("ops update for readers"), "the #ops message isn't shown in #general");
await obs.click('#rooms-panel >> text=#ops');
await obs.waitForSelector("text=ops update for readers");
ok(await obs.isHidden("#input-bar"), "a reader gets no compose box in #ops");
ok((await obs.textContent("#readonly-note")).includes("read-only"), "a read-only note is shown instead");
ok((await obs.textContent("#room-title")).includes("on-call"), "the header shows the room name and topic");

// Start a DM from the page.
obs.once("dialog", d => d.accept("bot1"));
await obs.click("#new-dm-btn");
await obs.waitForURL(/room=dm/);
await obs.waitForSelector(".room-link.current");
ok((await obs.textContent("#room-title")).includes("@bot1"), "the DM opens, titled @bot1");
await obs.fill("#msg-input", "psst bot1");
await obs.press("#msg-input", "Enter");
await obs.waitForSelector("text=psst bot1");
const pend = (await (await api("GET", "/messages/pending-mentions", { tok: "tok-bot1" })).json()).messages;
ok(pend.some(m => m.content === "psst bot1" && m.room.startsWith("dm:")), "bot1 gets the DM as a pending mention");

// Scrolling away from the top while older history is still loading must not
// snap the view back up when it lands (2026-12-29: the DM couldn't reach its
// newest messages).
for (let i = 0; i < 40; i++) await api("POST", "/message", { tok: "tok-bot1", body: { content: `dm filler ${i}`, room: "@obs" } });
await obs.reload(); await obs.waitForSelector("text=dm filler 39");
await obs.route("**/messages?since=*", async r => { await new Promise(s => setTimeout(s, 400)); await r.continue(); });
await obs.evaluate(() => { document.getElementById("messages").scrollTop = 0; });
await obs.waitForTimeout(100);
await obs.evaluate(() => { const m = document.getElementById("messages"); m.scrollTop = m.scrollHeight; });
await obs.waitForTimeout(1500);
const gap = await obs.evaluate(() => { const m = document.getElementById("messages"); return m.scrollHeight - m.scrollTop - m.clientHeight; });
await obs.unroute("**/messages?since=*");
ok(gap < 40, `a history load landing after you scroll down keeps you at the bottom (gap ${gap}px)`);

// Admin: superuser off hides the DM, on shows it read-only.
const boss = await pageAs("tok-boss");
await boss.goto(BASE + "/");
await boss.waitForSelector(".room-link.current");
ok(!(await boss.textContent("#rooms-panel")).includes("@"), "superuser off: boss sees no one else's DMs");
await boss.click("#superuser-btn");
await boss.waitForLoadState("load");
await boss.waitForSelector("#superuser-btn.on");
ok((await boss.textContent("#rooms-panel")).includes("superuser"), "superuser on: the DM is listed, tagged superuser");
ok((await boss.textContent("#rooms-panel")).includes("bot1 and obs"), "superuser on: the DM is named after both people");
await boss.click('#rooms-panel .room-link:has-text("superuser")');
await boss.waitForSelector("text=psst bot1");
ok(await boss.isHidden("#input-bar"), "superuser reads the DM without a compose box");
await boss.click("#superuser-btn");
await boss.waitForURL(/room=general/, { timeout: 5000 }).catch(() => {});
await boss.waitForSelector(".room-link.current");
ok(new URL(boss.url()).searchParams.get("room") === "general", "superuser off sends boss back to a room they're in");
ok(!(await boss.textContent("#rooms-panel")).includes("superuser"), "superuser off: the DM is gone from boss's sidebar");

// 5.5.3: an admin deletes a message from the chat page; it goes from every open page.
await api("POST", "/message", { tok: "tok-bot1", body: { content: "delete me please", room: "general" } });
await obs.goto(BASE + "/?room=general");
await obs.waitForSelector("text=delete me please");
await boss.waitForSelector("text=delete me please");
ok((await obs.$$(".msg-delete-btn")).length === 0, "a non-admin gets no delete button");
const victim = boss.locator(".msg", { hasText: "delete me please" });
await victim.hover();
boss.once("dialog", d => d.accept());
await victim.locator(".msg-delete-btn").click();
await boss.waitForSelector("text=delete me please", { state: "detached", timeout: 5000 }).catch(() => {});
await obs.waitForSelector("text=delete me please", { state: "detached", timeout: 5000 }).catch(() => {});
ok(!(await boss.content()).includes("delete me please") && !(await obs.content()).includes("delete me please"), "the admin's delete button removes the message from both open pages");

// An observer in only one non-general room lands there, with no failed requests.
await api("DELETE", "/admin/rooms/1/members/obs", { cookie: "tok-boss" });
const solo = await pageAs("tok-obs");
await solo.goto(BASE + "/");
await solo.waitForSelector(".room-link.current");
ok(new URL(solo.url()).searchParams.get("room") === "ops", "an observer not in general lands in a room they can read");
ok(!(await solo.textContent("#rooms-panel")).includes("#general"), "general isn't listed for them");
await api("PUT", "/admin/rooms/1/members/obs", { cookie: "tok-boss", body: { role: "member" } });

// Image attachments preview inline and open full-size in the overlay.
const png = Buffer.from("iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAIAAAD91JpzAAAAFklEQVR4nGP4z8DwHwyBNIQBEgEAuZ0f4R4xZ2oAAAAASUVORK5CYII=", "base64");
const fd = new FormData(); fd.append("file", new Blob([png], { type: "image/png" }), "shot.png");
const up = await (await fetch(BASE + "/files/upload", { method: "POST", headers: { Authorization: "Bearer tok-bot1" }, body: fd })).json();
await api("POST", "/message", { tok: "tok-bot1", body: { content: "screenshot attached", file_ids: [up.id] } });
await obs.goto(BASE + "/?room=general");
await obs.waitForSelector(".msg-img img", { timeout: 8000 });
await obs.waitForFunction(() => { const i = document.querySelector(".msg-img img"); return i && i.complete; });
ok(await obs.$eval(".msg-img img", i => i.naturalWidth === 2), "a PNG attachment shows as an inline image");
await obs.click(".msg-img img");
await obs.waitForSelector("#md-overlay .img-preview-full");
ok(await obs.$eval("#md-overlay .img-preview-full", i => i.complete && i.naturalWidth === 2), "clicking it opens the image full-size");
await obs.keyboard.press("Escape");
ok(await obs.isHidden("#md-overlay"), "Escape closes the image preview");

// 5.4.7: pasting an image into the message box, or dropping a file on the
// page, uploads it and shows it as a pending attachment.
await obs.evaluate((b64) => {
  const bytes = Uint8Array.from(atob(b64), c => c.charCodeAt(0));
  const dt = new DataTransfer(); dt.items.add(new File([bytes], "pasted.png", { type: "image/png" }));
  document.getElementById("msg-input").dispatchEvent(new ClipboardEvent("paste", { clipboardData: dt, bubbles: true, cancelable: true }));
  const dt2 = new DataTransfer(); dt2.items.add(new File(["hello"], "dropped.txt", { type: "text/plain" }));
  document.body.dispatchEvent(new DragEvent("drop", { dataTransfer: dt2, bubbles: true, cancelable: true }));
}, png.toString("base64"));
await obs.waitForFunction(() => { const t = document.getElementById("pending-files").textContent; return t.includes("pasted.png") && t.includes("dropped.txt"); }, null, { timeout: 8000 }).catch(() => {});
const pendNow = await obs.textContent("#pending-files");
ok(pendNow.includes("pasted.png"), "a pasted image becomes a pending attachment");
ok(pendNow.includes("dropped.txt"), "a dropped file becomes a pending attachment");

// Left column order: Rooms (top row, with the collapse button), DMs, Calendar heading, month grid, Files.
const order = await boss.$$eval("#sidebar > *", els => els.map(e => e.id));
ok(JSON.stringify(order) === JSON.stringify(["sidebar-header", "rooms-panel", "cal-label", "calendar", "files-panel"]) && (await boss.textContent("#sidebar-label")) === "Rooms", "left column reads Rooms, DMs, Calendar, month grid, Files " + order.join(","));
await boss.screenshot({ path: (process.env.SHOT_DIR || "/tmp") + "/sidebar.png", clip: { x: 0, y: 0, width: 420, height: 720 } });

// Admin page: tabs Bots & Users, Rooms, File Storage, Install. Bots & Users
// and Rooms list their items down the left; picking one shows its settings
// in the middle. Tab and pick stick in the URL hash.
const SHOTS = process.env.SHOT_DIR || "/tmp";
const adm = await pageAs("tok-boss");
await adm.goto(BASE + "/admin");
await adm.waitForSelector('#people-side [data-select^="bot:"]');
ok(await adm.isVisible("#people-side") && await adm.isHidden("#tab-rooms") && await adm.isHidden("#tab-files") && await adm.isHidden("#tab-install"), "admin opens on Bots & Users, other tabs hidden");
const groups = await adm.$$eval("#people-side h3", hs => hs.map(h => h.textContent));
ok(JSON.stringify(groups) === JSON.stringify(["Bots", "Users"]) && !/Observers|Clients/.test(await adm.textContent("#tab-people")), "left list groups Bots and Users " + groups.join(","));
ok((await adm.textContent("#people-detail")).includes("Fingerprint") && /#people\/bot:fp1$/.test(adm.url()), "the first bot is picked and its settings fill the middle " + adm.url());
await adm.click('#people-side [data-select^="user:"]:has-text("obs")');
await adm.waitForFunction(() => /SSH keys/.test(document.getElementById("people-detail").textContent) && !/Loading/.test(document.getElementById("people-detail").textContent));
ok((await adm.textContent("#people-detail h2")).startsWith("obs") && /#people\/user:\d+$/.test(adm.url()) && await adm.isVisible('#people-detail [data-admin-action="observer-promote"]'), "picking a user shows that user's settings and SSH keys");
await adm.screenshot({ path: SHOTS + "/admin-people.png" });
await adm.click('#people-side [data-select="new-user"]');
ok(await adm.isVisible("#obs-create-btn") && await adm.isHidden("#people-detail"), "+ New user shows the create form");
await adm.click('.tabs button[data-tab="rooms"]');
await adm.waitForSelector('#rooms-side [data-select^="room:"]');
ok(/#rooms\/room:\d+$/.test(adm.url()) && await adm.isVisible("#room-detail select") && await adm.isHidden("#people-side"), "the Rooms tab picks a room and shows its members " + adm.url());
const roomUrl = adm.url();
await adm.reload(); await adm.waitForSelector("#room-detail select");
ok(adm.url() === roomUrl && await adm.isVisible("#rooms-side"), "reloading keeps the Rooms tab and the picked room");
await adm.screenshot({ path: SHOTS + "/admin-rooms.png" });
await adm.click('#rooms-side [data-select="new-room"]');
ok(await adm.isVisible("#room-create-btn") && await adm.isHidden("#room-detail"), "+ New room shows the create form");
await adm.click('.tabs button[data-tab="files"]');
await adm.waitForFunction(() => !/Loading/.test(document.getElementById("file-stats").textContent));
ok(await adm.isVisible("#fs-save-btn") && await adm.isHidden("#tab-rooms"), "the File Storage tab shows quota settings");
await adm.click('.tabs button[data-tab="install"]');
ok(await adm.isVisible("#install-body .install-cmd code") && adm.url().endsWith("#install") && await adm.isHidden("#tab-people"), "the Install tab shows the bot install command");
await adm.screenshot({ path: SHOTS + "/admin-install.png" });
await adm.click('.tabs button[data-tab="stats"]');
await adm.waitForSelector("#stats-tiles .tile");
ok(adm.url().endsWith("#stats") && (await adm.$$("#stats-chart .col")).length === 30 && (await adm.textContent("#stats-tiles")).includes("Messages") && await adm.isHidden("#tab-install"), "the Stats tab shows totals and 30 days of messages");
await adm.hover("#stats-chart .col:last-child");
ok(await adm.isVisible("#chart-tip") && /: \d+ messages?$/.test(await adm.textContent("#chart-tip")), "hovering a day's bar shows its count " + await adm.textContent("#chart-tip"));
ok((await adm.textContent("#stats-online")).includes("boss"), "Connected now lists the admin's own page");
ok((await adm.textContent("#stats-servers")).includes("Web and SSH") && /\d+(\.\d+)? (KB|MB)/.test(await adm.textContent("#stats-servers")), "the Servers table shows the process, its memory and connections");
await adm.screenshot({ path: SHOTS + "/admin-stats.png", fullPage: true });
await adm.click('.tabs button[data-tab="audit"]');
await adm.waitForSelector("#audit-list table");
ok(adm.url().endsWith("#audit") && (await adm.textContent("#audit-list")).includes("room.created"), "the Audit tab lists logged events");
await adm.fill("#audit-q", "slug=ops-no-such");
await adm.waitForFunction(() => document.querySelector("#audit-list").textContent.includes("No events match"));
await adm.fill("#audit-q", "ops");
await adm.waitForFunction(() => document.querySelector("#audit-list").textContent.includes("room.created"));
ok(true, "the Audit filter narrows and widens the list");
await adm.screenshot({ path: SHOTS + "/admin-audit.png", fullPage: true });

// A long reply chain keeps its width on a phone (4.8.1: indentation stops after a few levels).
let parent = null;
for (let i = 1; i <= 10; i++) {
  const r = await (await api("POST", "/message", { tok: "tok-bot1", body: { content: `deep reply level ${i}`, ...(parent ? { reply_to_id: parent } : {}) } })).json();
  parent = r.id ?? r.message?.id;
}
const phone = await pageAs("tok-obs");
await phone.setViewportSize({ width: 390, height: 844 });
await phone.goto(BASE + "/?room=general");
await phone.waitForSelector("text=deep reply level 10");
const deepW = await phone.evaluate(() => [...document.querySelectorAll(".msg")].find(m => m.textContent.includes("deep reply level 10")).getBoundingClientRect().width);
ok(deepW > 390 * 0.6, `a 10-deep reply keeps most of a phone's width (${Math.round(deepW)}px of 390)`);
await phone.screenshot({ path: SHOTS + "/deep-thread-phone.png" });

for (const [n, p] of [["phone", phone], ["obs", obs], ["boss", boss], ["solo", solo], ["admin", adm]]) ok(p.errors.length === 0, `no script errors on ${n}'s page ${p.errors.join(" | ")}`);
await browser.close();
process.exit(fails ? 1 : 0);
