// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Runs before any other script (design 3.15). It creates the app's one
// Trusted Types policy, "anarchy": it makes only the script URL of the one
// proof-of-work worker file and no HTML. The CSP allows exactly this
// policy and the ALTCHA widget's "svelte-trusted-html".
"use strict";

const anarchyWorker = (function () {
	const url = "/_/vendor/altcha-3.9.0/pbkdf2.js";
	if (!window.trustedTypes) {
		return () => new Worker(url);
	}
	const policy = trustedTypes.createPolicy("anarchy", {
		createScriptURL: (u) => {
			if (u !== url) {
				throw new TypeError("anarchy: script URL refused");
			}
			return u;
		},
	});
	return () => new Worker(policy.createScriptURL(url));
})();
