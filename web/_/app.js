// SPDX-License-Identifier: AGPL-3.0-or-later
//
// The booking page and the link pages (design 3.2). Rules kept here:
// - text only through textContent: no HTML is ever built from data;
// - the link token lives in the URL fragment and is sent only by the
//   button's POST, never on page load;
// - nothing a guest types is shown to anyone else: the page shows only
//   free times and the tenant's public settings;
// - every request goes to this origin, without cookies or referrer.
"use strict";

(function () {
	const $ = (id) => document.getElementById(id);
	const fill = (s, vals) => s.replace(/\{(\w+)\}/g, (all, k) => (vals && Object.hasOwn(vals, k) ? String(vals[k]) : all));
	const say = (el, key, vals) => {
		el.textContent = fill(STRINGS[key], vals);
	};

	const page = /^\/([a-z0-9-]{3,30})\/(confirm|cancel|nomail|reschedule)?$/.exec(location.pathname);
	const route = page ? page[2] || "book" : "";
	const api = page ? "/api/" + page[1] + "/" : "";
	const idRe = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
	const macRe = /^[A-Za-z0-9_-]{43}$/;
	const slotRe = /^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}Z)\/([1-9]\d{1,2})$/;

	// An answer that is not 200 or 202; status 0 when there was none.
	class Failed extends Error {
		constructor(status) {
			super("status " + status);
			this.status = status;
		}
	}

	async function call(path, body) {
		const init = { credentials: "omit", cache: "no-store", redirect: "error", referrerPolicy: "no-referrer" };
		if (body !== undefined) {
			init.method = "POST";
			init.headers = { "Content-Type": "application/json" };
			init.body = JSON.stringify(body);
		}
		let r;
		try {
			r = await fetch(path, init);
		} catch {
			throw new Failed(0);
		}
		if (r.status !== 200 && r.status !== 202) {
			throw new Failed(r.status);
		}
		return r.json();
	}

	// The message for a failed call. On the reschedule page a 503 means
	// moves are stopped (design 3.18): the guest is told to reply instead.
	const problem = (err) => {
		const s = err instanceof Failed ? err.status : 0;
		if (s === 503 && route === "reschedule") {
			return "rescheduleOff";
		}
		return s === 404 ? "notFound" : s === 503 || s === 429 ? "busy" : "failed";
	};

	// The footer: "Source" (with the build's version and commit when the
	// release wrote them) and "Licences".
	function footer() {
		say($("source"), "source");
		say($("licences"), "licences");
		call("/_/build.json")
			.then((b) => {
				if (typeof b.version === "string" && /^[0-9A-Za-z.+~-]{1,64}$/.test(b.version)) {
					$("source").textContent = STRINGS.source + " (" + b.version + ")";
				}
				if (typeof b.commit === "string" && /^[0-9a-f]{40}$/.test(b.commit)) {
					$("source").href = "https://github.com/al-maisan/anarchy/tree/" + b.commit;
				}
			})
			.catch(() => {});
	}

	// The slots of the run encoding (design 3.5): {base, len, runs: [[offset
	// in minutes, count]]}, as [start in ms, slot ID].
	function expand(e) {
		const out = [];
		if (!e || !Array.isArray(e.runs) || e.runs.length === 0) {
			return out;
		}
		const base = Date.parse(e.base);
		if (!Number.isInteger(e.len) || e.len < 10 || e.len > 240 || !Number.isFinite(base)) {
			throw new Failed(0);
		}
		for (const r of e.runs) {
			if (!Array.isArray(r) || !Number.isInteger(r[0]) || !Number.isInteger(r[1]) || r[0] < 0 || r[1] < 1) {
				throw new Failed(0);
			}
			for (let i = 0; i < r[1] && out.length < 20000; i++) {
				const t = base + (r[0] + i * e.len) * 60000;
				out.push([t, new Date(t).toISOString().slice(0, 16) + "Z/" + e.len]);
			}
		}
		return out;
	}

	let zone = "UTC";
	function when(slot) {
		const m = slotRe.exec(slot);
		if (!m) {
			return "";
		}
		const start = Date.parse(m[1]);
		const f = (opts) => new Intl.DateTimeFormat("en", { timeZone: zone, ...opts }).format(start);
		return f({ dateStyle: "full", timeStyle: "short" }) + " (" + m[2] + " min, " + zone + ")";
	}

	function setup(cfg) {
		if (typeof cfg.time_zone === "string") {
			try {
				new Intl.DateTimeFormat("en", { timeZone: cfg.time_zone });
				zone = cfg.time_zone;
			} catch {
				zone = "UTC";
			}
		}
		const title = typeof cfg.title === "string" ? cfg.title : "";
		$("title").textContent = title;
		document.title = title || document.title;
		const tenant = typeof cfg.display_name === "string" ? cfg.display_name : "";
		const host = typeof cfg.privacy_host === "string" && cfg.privacy_host !== "" ? cfg.privacy_host : STRINGS.privacyHost;
		const keep = Number.isInteger(cfg.keep_days) && cfg.keep_days > 0 ? fill(STRINGS.privacyKeep, { days: cfg.keep_days }) : "";
		say($("privacy"), "privacy", { tenant, host, keep });
	}

	// The link token and slot from the URL fragment "#t=<token>&s=<slot>".
	function fragment() {
		const p = new URLSearchParams(location.hash.slice(1));
		const t = p.get("t") || "";
		const s = p.get("s") || "";
		const [h, mac, extra] = t.split(".");
		const ok = extra === undefined && macRe.test(mac || "") && (route === "nomail" ? /^[0-9a-f]{64}$/.test(h) : idRe.test(h));
		return { token: ok ? t : "", slot: slotRe.test(s) ? s : "" };
	}

	// The proof-of-work widget for one POST route: it registers the one
	// worker, and keeps the payload of the last solved challenge.
	function proof() {
		// Set before the widget exists: its footer writes HTML from a string,
		// which Trusted Types refuse, so it is turned off.
		$altcha.algorithms.set("PBKDF2/SHA-256", anarchyWorker);
		$altcha.defaults.set({ hideFooter: true });
		const w = document.createElement("altcha-widget");
		w.id = "altcha";
		w.setAttribute("challenge", api + "challenge/" + route);
		$("pow").append(w);
		const st = { payload: "" };
		w.addEventListener("statechange", (ev) => {
			st.payload = ev.detail && ev.detail.state === "verified" && typeof ev.detail.payload === "string" ? ev.detail.payload : "";
		});
		st.reset = () => {
			st.payload = "";
			w.reset();
		};
		return st;
	}

	// Sends one POST once the proof of work is done; done gets the answer.
	function sender(pow, body, done) {
		let busy = false;
		return async (ev) => {
			ev.preventDefault();
			if (busy) {
				return;
			}
			if (!pow.payload) {
				say($("dialog-status"), "proofHint");
				return;
			}
			busy = true;
			$("send").disabled = true;
			try {
				await call(api + route, { ...body(), altcha: pow.payload });
				done();
			} catch (err) {
				say($("dialog-status"), err instanceof Failed && err.status === 400 && route === "book" ? "badInput" : problem(err));
				pow.reset();
			} finally {
				busy = false;
				$("send").disabled = false;
			}
		};
	}

	async function linkPage() {
		const { token, slot } = fragment();
		$("form").hidden = true;
		say($("title"), route + "Title");
		if (!token) {
			say($("status"), "badLink");
			return;
		}
		try {
			setup(await call(api + "config"));
		} catch (err) {
			say($("status"), problem(err));
			return;
		}
		if (slot && route !== "nomail") {
			say($("slot"), "linkSlot", { time: when(slot) });
		}
		say($("send"), route + "Button");
		const pow = proof();
		$("form").addEventListener(
			"submit",
			sender(pow, () => ({ token }), () => {
				$("form").hidden = true;
				say($("status"), "linkDone");
			})
		);
		$("form").hidden = false;
	}

	async function bookPage() {
		const link = route === "reschedule" ? fragment() : null;
		if (link && !link.token) {
			say($("status"), "badLink");
			return;
		}
		say($("status"), "loading");
		let cfg, slots;
		try {
			[cfg, slots] = await Promise.all([call(api + "config"), call(api + "slots")]);
			setup(cfg);
			slots.list = expand(slots.slots);
		} catch (err) {
			say($("status"), problem(err));
			return;
		}
		if (link) {
			say($("title"), "rescheduleTitle");
		}
		if (!link && slots.new_bookings !== true) {
			say($("status"), "newBookingsOff");
			return;
		}
		if (slots.list.length === 0) {
			say($("status"), "noSlots");
			return;
		}
		say($("status"), "pick");
		if (link && link.slot) {
			$("status").textContent = fill(STRINGS.linkSlot, { time: when(link.slot) }) + " " + STRINGS.pick;
		}

		const dialog = $("dialog");
		const pow = proof();
		let chosen = "";
		let id = "";
		say($("l-name"), "name");
		say($("l-email"), "email");
		say($("l-note"), "note");
		say($("close"), "cancel");
		if (link) {
			$("fields").hidden = true;
			for (const el of [$("name"), $("email")]) {
				el.required = false;
			}
		}
		$("close").addEventListener("click", () => dialog.close());
		const body = () => {
			if (link) {
				return { token: link.token, slot: chosen };
			}
			const b = { id, slot: chosen, name: $("name").value.trim(), email: $("email").value.trim() };
			const note = $("note").value.trim();
			if (note !== "") {
				b.note = note;
			}
			return b;
		};
		$("form").addEventListener(
			"submit",
			sender(pow, body, () => {
				dialog.close();
				$("calendar").hidden = true;
				say($("status"), link ? "rescheduleDone" : "bookDone");
			})
		);
		const open = (slot) => {
			if (slot !== chosen) {
				chosen = slot;
				id = crypto.randomUUID(); // a retry for the same slot keeps its ID
			}
			say($("dialog-title"), link ? "rescheduleButton" : "bookTitle", { time: when(slot) });
			say($("send"), link ? "move" : "send");
			$("dialog-status").textContent = "";
			dialog.showModal();
		};

		const wide = matchMedia("(min-width: 48em)");
		const len = slots.list.length ? Number(slotRe.exec(slots.list[0][1])[2]) : 30;
		const cal = new FullCalendar.Calendar($("calendar"), {
			initialView: wide.matches ? "timeGridWeek" : "listWeek",
			initialDate: new Date(slots.list[0][0]),
			timeZone: zone,
			locale: "en",
			headerToolbar: { start: "prev,next", center: "title", end: "" },
			allDaySlot: false,
			height: "auto",
			editable: false,
			selectable: false,
			eventClass: "slot",
			eventInteractive: true,
			events: slots.list.map(([t, sid]) => ({ id: sid, start: new Date(t), end: new Date(t + len * 60000), title: STRINGS.free })),
			eventClick: (info) => {
				info.jsEvent.preventDefault();
				open(info.event.id);
			},
		});
		wide.addEventListener("change", () => cal.changeView(wide.matches ? "timeGridWeek" : "listWeek"));
		cal.render();
	}

	footer();
	if (!page) {
		say($("status"), "notFound");
		return;
	}
	// A link page reads its fragment once; a changed fragment in an open
	// tab (no new page load) loads the page again, so a fresh load stays
	// the only code path (#92).
	if (route !== "book") {
		addEventListener("hashchange", () => location.reload());
	}
	(route === "book" || route === "reschedule" ? bookPage : linkPage)();
})();
