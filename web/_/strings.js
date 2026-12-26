// SPDX-License-Identifier: AGPL-3.0-or-later
//
// Every text of the web app, in English (design 3.2: one file per
// language). Values are plain text: the app only ever puts them into
// textContent. "{x}" marks a value the app fills in.
"use strict";

const STRINGS = Object.freeze({
	loading: "Loading…",
	notFound: "This page does not exist.",
	busy: "The booking page is busy. Please try again in a few minutes.",
	failed: "Something went wrong. Please try again.",
	noSlots: "There are no free times at the moment.",
	newBookingsOff: "New bookings are paused. Existing bookings can still be moved.",
	free: "Free",
	pick: "Pick a time:",
	bookTitle: "Book {time}",
	name: "Your name",
	email: "Your email",
	note: "Note (optional)",
	send: "Book",
	move: "Move",
	cancel: "Close",
	proofHint: "Please tick the box first.",
	badInput: "Please check your name, email and note.",
	bookDone: "Check your inbox: we sent you a mail to confirm the booking. No mail after 5 minutes? Please try again.",
	badLink: "This link is not complete. Please open it again from your mail.",
	linkSlot: "Booking: {time}",
	linkDone: "Thank you. You get a mail in a few minutes.",
	rescheduleDone: "Thank you. You get a mail in a few minutes. If none comes, the time may be taken: please pick another one. To send the same time again, please wait 10 minutes.",
	confirmTitle: "Confirm your booking",
	confirmButton: "Confirm",
	cancelTitle: "Cancel your booking",
	cancelButton: "Cancel the booking",
	nomailTitle: "Never mail me again",
	nomailButton: "Never mail me again",
	rescheduleTitle: "Move your booking",
	rescheduleButton: "Move to {time}",
	rescheduleOff: "Cannot reschedule now, please reply to this mail.",
	privacy: "You book with {tenant}. This page is hosted by {host}. Your name, email and note are kept in the booking and in {tenant}'s calendar{keep}. No tracking, no cookies.",
	privacyKeep: " until {days} days after the meeting",
	privacyHost: "the operator of this site",
	source: "Source",
	licences: "Licences",
});
