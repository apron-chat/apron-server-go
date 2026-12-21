import { expect, type BrowserContext, type Dialog, type Locator, type Page } from '@playwright/test';

export function composer(page: Page): Locator {
	return page.getByRole('textbox', { name: 'Message', exact: true });
}

export async function openChat(page: Page): Promise<void> {
	await page.goto('/');
	await page.waitForLoadState('domcontentloaded');
	await expect(page.getByRole('main', { name: 'Conversation' }).getByRole('heading', { name: 'General', exact: true })).toBeVisible();
	await expect(page.getByTestId('connection-status')).toHaveText('Connected');
	await expect(composer(page)).toBeVisible();
	await expect(composer(page)).toBeEnabled();
}

export async function sendMessage(page: Page, text: string): Promise<void> {
	await composer(page).fill(text);
	await page.getByRole('button', { name: 'Send message', exact: true }).click();
}

export function messageByText(page: Page, text: string): Locator {
	return page.locator('article[data-message-id]').filter({ hasText: text }).first();
}

export async function waitForMessage(page: Page, text: string): Promise<Locator> {
	const message = messageByText(page, text);
	await expect(message, `message did not appear: ${text}`).toBeVisible();
	return message;
}

export async function waitForDeletedMessage(page: Page, eventId: string): Promise<Locator> {
	const message = page.locator(`article[data-message-id="${eventId}"]`);
	await expect(message, `deleted message did not appear for message ${eventId}`).toBeVisible();
	await expect(message.getByText('Message deleted', { exact: true })).toBeVisible();
	return message;
}

/**
 * The message action toolbar shows on hover or focus, so reveal it before clicking. Focus keeps
 * it up (`:focus-within`) even when the pane moves under the pointer, as it does while a room's
 * history and thread cards fill in, or when a tall message has to be scrolled to its toolbar.
 */
export async function messageAction(message: Locator, name: string): Promise<Locator> {
	const button = message.getByRole('button', { name, exact: true });
	// The message may still be moving as the feed fills in, which fails a
	// hover ("element is not stable") or hides the toolbar again: retry the
	// reveal until the button shows.
	await expect(async () => {
		await message.scrollIntoViewIfNeeded({ timeout: 2_000 });
		await message.hover({ timeout: 2_000 });
		await message.focus({ timeout: 2_000 });
		await expect(button).toBeVisible({ timeout: 1_000 });
	}).toPass({ timeout: 15_000 });
	return button;
}

/** Opens the toolbar's "More" menu, where Select and Delete live. */
export async function moreAction(message: Locator, name: string): Promise<Locator> {
	await (await messageAction(message, 'More actions')).click();
	return message.getByRole('button', { name, exact: true });
}

/** The editor of a message being edited: the pane's composer, which the web client edits in. */
export function messageEditor(page: Page): { field: Locator; save: Locator } {
	return {
		field: page.getByRole('textbox', { name: 'Edit message', exact: true }),
		save: page.getByRole('button', { name: 'Save changes', exact: true })
	};
}

export async function editMessage(message: Locator, text: string): Promise<void> {
	await (await messageAction(message, 'Edit message')).click();
	const { field, save } = messageEditor(message.page());
	await expect(field).toBeVisible();
	await field.fill(text);
	await save.click();
	await expect(field).toHaveCount(0);
}

export async function deleteMessage(page: Page, message: Locator): Promise<void> {
	page.once('dialog', (dialog) => dialog.accept());
	await (await moreAction(message, 'Delete message')).click();
}

/**
 * The profile bar's one button, which opens Preferences at its Profile section. Its name says whose profile it is
 * (`Open preferences. Your profile on <server>: <name>`, then `, <status>` when one is set).
 */
export function preferencesButton(page: Page): Locator {
	return page.getByRole('button', { name: /^Open preferences/ });
}

/** The Preferences dialog: your profile (its first section), notifications, appearance, media and history. */
export function preferencesDialog(page: Page): Locator {
	return page.getByRole('dialog', { name: 'Preferences' });
}

/**
 * Opens Preferences from the profile bar, which opens it at Profile, and then the section named, a press away in its
 * navigation. Returns the dialog.
 */
export async function openPreferences(page: Page, section: string = 'Profile'): Promise<Locator> {
	const dialog = preferencesDialog(page);
	if (!(await dialog.count())) await preferencesButton(page).click();
	await expect(dialog).toBeVisible();
	const tab = dialog.getByRole('navigation', { name: 'Preference sections' }).getByRole('button', { name: section, exact: true });
	if ((await tab.getAttribute('aria-current')) !== 'page') await tab.click();
	await expect(tab).toHaveAttribute('aria-current', 'page');
	return dialog;
}

/** Your profile, Preferences' first section: the handle, avatar, bio, how you sign in and Sign out. Returns the dialog. */
export async function openProfile(page: Page): Promise<Locator> {
	const dialog = await openPreferences(page);
	await expect(dialog.getByTestId('display-name-input')).toBeVisible();
	return dialog;
}

/**
 * Closes Preferences with its close button. The open section is in the page's address, which closing takes back
 * out: wait for that, so a Preferences opened next isn't closed again by it.
 */
export async function closePreferences(page: Page): Promise<void> {
	const dialog = preferencesDialog(page);
	await dialog.getByRole('button', { name: 'Close preferences', exact: true }).click();
	await expect(dialog).toHaveCount(0);
	await expect(page).not.toHaveURL(/[#&]preferences=/);
}

/**
 * The connect screen from the server pane's Connect to another server…, which the rooms list's head opens. It opens at
 * choosing the server, the Server field (`server-url-input`) alone. Continue is for the server already in the field, the
 * connected one: it offers that server's ways in, with the server as it shows itself (`connect-server`) at the top.
 * Another server typed there reads Connect (named "Connect, in a new tab"), which opens it in a new tab; to join
 * another in this tab, Disconnect first. With `signIn`, Continue goes on to the ways in. Returns the form.
 */
export async function openConnectScreen(page: Page, options: { signIn?: boolean } = {}): Promise<Locator> {
	await page.getByRole('button', { name: /^Server: / }).click();
	await page.getByTestId('server-pane').getByRole('button', { name: 'Connect to another server…', exact: true }).click();
	const card = page.getByRole('form', { name: 'Sign in' });
	await expect(card).toBeVisible();
	if (options.signIn) {
		await card.getByRole('button', { name: 'Continue', exact: true }).click();
		await expect(card.getByTestId('connect-server')).toBeVisible();
	}
	return card;
}

const escapeRegExp = (text: string) => text.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');

/** The profile bar's button once the server knows you by `name`. */
export function profileNamed(page: Page, name: string): Locator {
	return page.getByRole('button', { name: new RegExp(`^Open preferences\\..* Your profile on .*: ${escapeRegExp(name)}(,|$)`) });
}

/** Sets the handle the server knows you by, through Preferences' Profile. */
export async function setDisplayName(page: Page, name: string): Promise<void> {
	const dialog = await openProfile(page);
	await dialog.getByTestId('display-name-input').fill(name);
	await dialog.getByRole('button', { name: 'Save', exact: true }).click();
	await expect(dialog.getByText('Saved.', { exact: true })).toBeVisible();
	await closePreferences(page);
	await expect(profileNamed(page, name)).toBeVisible();
}

/** The `user_id` the server assigned this page, as Preferences' Profile shows it. */
export async function userIdOf(page: Page): Promise<string> {
	const dialog = await openProfile(page);
	const id = (await dialog.locator('.ap-profedit-hint code').first().textContent())?.trim() ?? '';
	await closePreferences(page);
	expect(id).toMatch(/\S/);
	return id;
}

/**
 * A virtual authenticator (Chromium's WebAuthn domain) on the page, holding the given credentials, for passkeys
 * against the real Go verifier; the page must be on localhost, the default RP ID.
 */
export async function addAuthenticator(page: Page, context: BrowserContext, credentials: any[] = []) {
	const cdp = await context.newCDPSession(page);
	await cdp.send('WebAuthn.enable');
	const { authenticatorId } = await cdp.send('WebAuthn.addVirtualAuthenticator', { options: {
		protocol: 'ctap2', transport: 'internal', hasResidentKey: true,
		hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true
	} });
	for (const credential of credentials) await cdp.send('WebAuthn.addCredential', { authenticatorId, credential });
	return { credentials: async () => (await cdp.send('WebAuthn.getCredentials', { authenticatorId })).credentials };
}

/**
 * Makes the page's guest an account with a new passkey, through Profile's Sign in, which opens the connect screen at
 * a passkey: it keeps its `user_id`, and its session resumes with a bearer token after a disconnect or a reload (a
 * guest's ends with its connection).
 */
export async function signUpWithPasskey(page: Page, context: BrowserContext): Promise<{ credentials: () => Promise<any[]> }> {
	const authenticator = await addAuthenticator(page, context);
	await (await openProfile(page)).getByRole('button', { name: 'Sign in', exact: true }).click();
	const card = page.getByRole('form', { name: 'Sign in' });
	await card.getByRole('radiogroup', { name: 'Passkey', exact: true }).getByRole('radio', { name: /^Create account/ }).click();
	await card.getByRole('button', { name: 'Create account with passkey', exact: true }).click();
	await expect(card).toHaveCount(0);
	return authenticator;
}

/**
 * Picks one message with a shift-click and moves it through the selection bar: to a thread by title, or back
 * to the room. apron-web's Move to… opens a room picker at the room's threads, where the room is "Back to
 * <room>"; earlier builds list the threads under Move to thread ▾, with the room as "Move to room".
 */
export async function moveMessage(page: Page, message: Locator, destination: string | 'room'): Promise<void> {
	await message.click({ modifiers: ['Shift'] });
	const bar = page.getByTestId('selection-bar');
	await expect(bar).toContainText('1 message selected');
	const move = bar.getByRole('button', { name: /^Move to(?:…| thread ▾)$/ });
	const listed = (await move.textContent())?.includes('▾') ? bar : page.getByRole('dialog', { name: 'Move messages to', exact: true });
	await move.click();
	await listed.getByRole('option', { name: destination === 'room' ? /^(?:Move to room|Back to .+)$/ : destination, exact: true }).click();
	await expect(bar).toHaveCount(0);
}

/** Words that find each emoji the tests react with in the picker's search. */
const EMOJI_SEARCH: Record<string, string> = {
	'👍': 'thumbs up', '❤️': 'red heart', '😂': 'joy', '🎉': 'tada', '😮': 'open mouth', '😢': 'cry', '👀': 'eyes', '✅': 'check mark button'
};

/** Opens the full emoji picker from a message's React action and toggles one emoji. */
export async function reactTo(message: Locator, emoji: string): Promise<void> {
	await (await messageAction(message, 'React')).click();
	await pickFromEmojiPicker(message.page(), EMOJI_SEARCH[emoji] ?? emoji, emoji);
}

/** The reaction chip for one emoji under a message. */
export function reactionChip(message: Locator, emoji: string): Locator {
	return message.locator(`[data-testid="reaction-chip"][data-emoji="${emoji}"]`);
}

/**
 * Starts a thread from a message, as its Start thread dialog suggests it (titled
 * after the message's first line; with `description`, the message quoted as its
 * description), and waits until the new thread is open; returns its room ID.
 */
export async function startThread(page: Page, message: Locator, options: { description?: boolean } = {}): Promise<string> {
	await (await messageAction(message, 'Start thread')).click();
	const dialog = page.getByRole('dialog', { name: 'Start thread', exact: true });
	if (options.description) {
		// apron-web keeps the message's quote behind "Add description", and sends it only once that field is open.
		await dialog.getByRole('button', { name: 'Add description', exact: true }).click();
		await expect(dialog.getByTestId('description-input')).toBeVisible();
	}
	await dialog.getByRole('button', { name: 'Start thread', exact: true }).click();
	await expect(dialog).toHaveCount(0);
	await expect(page.getByRole('button', { name: 'Back to room', exact: true })).toBeVisible();
	// The row is in the sidebar, which is a page of its own on phones: attached, not necessarily visible.
	const selected = page.locator('[data-testid="thread-list"] button[data-thread][aria-current="page"]');
	await expect(selected).toHaveCount(1);
	const threadId = await selected.getAttribute('data-thread');
	expect(threadId).toBeTruthy();
	return threadId!;
}

/**
 * Opens a thread: its sidebar row once this page has joined it, else its card
 * in the room, which reads it through history without joining it (a thread's
 * members are only those who joined, PROTOCOL.md §4.2.2, and only they receive
 * its messages live). Waits until it is the open pane; with `join`, until it
 * is joined as well.
 */
/**
 * One of the room header's ⋯ actions (`edit-room`, `leave-room`), with the menu
 * opened for it. A menu item closes the menu when clicked; to only look, press
 * Escape after.
 */
export async function roomAction(page: Page, testId: 'edit-room' | 'leave-room'): Promise<Locator> {
	// apron-web shows a room's description over its conversation, whose header has no ⋯ menu while it shows: shut it
	// first (older versions show no such sheet).
	const closeDescription = page.getByRole('button', { name: 'Close description', exact: true });
	if (await closeDescription.count()) await closeDescription.click();
	const menu = page.getByTestId('room-actions');
	if ((await menu.getAttribute('aria-expanded')) !== 'true') await menu.click();
	return page.getByTestId(testId);
}

/**
 * Where a room's or thread's title and description are edited, once Edit is chosen (`roomAction(page, 'edit-room')`):
 * apron-web edits them where the description reads, the title in the header and the description in the sheet over the
 * conversation, with Cancel and Save in the header; older versions in a dialog named "Edit room" or "Edit thread". Its
 * fields and buttons are found within what this returns, the same in either; once it is saved or cancelled, its title
 * field is gone in both.
 */
export async function roomEditor(page: Page, kind: 'room' | 'thread'): Promise<Locator> {
	const noun = kind === 'thread' ? 'Thread' : 'Room';
	await expect(page.getByRole('textbox', { name: `${noun} title`, exact: true })).toBeVisible();
	const dialog = page.getByRole('dialog', { name: `Edit ${kind}`, exact: true });
	return (await dialog.count()) ? dialog : page.locator('body');
}

/**
 * Cancels an edit (`roomEditor`), discarding what was typed: apron-web asks first whether to discard a changed title
 * or description, and this says yes; older versions don't ask.
 */
export async function cancelRoomEdit(page: Page, editor: Locator): Promise<void> {
	const discard = (dialog: Dialog) => void dialog.accept();
	page.on('dialog', discard);
	try {
		await editor.getByRole('button', { name: 'Cancel', exact: true }).click();
	} finally {
		page.off('dialog', discard);
	}
}

/**
 * Joins a room you haven't, from the sidebar's listing of them (`room_list` with `not_joined`), opening that section
 * first when it is folded: apron-web shows it open, but it folds and older versions start it folded. Picking the row
 * opens the room to read without joining it, and the header's Join joins it (older versions joined on the pick, and
 * show no Join).
 */
export async function joinListedRoom(page: Page, roomId: string): Promise<void> {
	const section = page.getByTestId('browse-rooms');
	if ((await section.getAttribute('aria-expanded')) !== 'true') await section.click();
	const row = page.getByTestId('room-directory').locator(`[data-join="${roomId}"]`);
	await row.click();
	const joined = page.getByTestId('room-list').locator(`button[data-room="${roomId}"]`);
	const join = page.getByTestId('join-room');
	await expect(joined.or(join).first()).toBeVisible();
	if (await join.count()) await join.click();
	await expect(joined).toBeVisible();
}

export async function openThread(page: Page, threadId: string, options: { join?: boolean } = {}): Promise<void> {
	const row = page.locator(`[data-testid="thread-list"] button[data-thread="${threadId}"]`);
	const card = page.locator(`[data-testid="thread-card"][data-thread="${threadId}"]`);
	await expect(row.or(card).first()).toBeVisible();
	if (await row.count()) await row.click();
	else await card.click();
	await expect(page.locator(`[data-testid="thread-list"] button[data-thread="${threadId}"][aria-current="page"]`)).toHaveCount(1);
	if (!options.join) return;
	// `join`: make it live too, with the header's Join when this page hasn't joined it.
	const join = page.getByTestId('join-room');
	if (await join.count()) {
		await join.click();
		await expect(join).toHaveCount(0);
	}
	await expect(await roomAction(page, 'leave-room')).toBeVisible();
	await page.keyboard.press('Escape');
}

/** The full emoji picker's popover (emoji-mart inside it, in a shadow root Playwright's locators pierce). */
export function emojiPicker(page: Page): Locator {
	return page.getByRole('dialog', { name: 'Emoji picker', exact: true });
}

/** Waits for the full picker to finish loading, then searches it and picks the first match with this glyph. */
export async function pickFromEmojiPicker(page: Page, search: string, emoji: string): Promise<void> {
	const picker = emojiPicker(page);
	await expect(picker).toHaveAttribute('data-state', 'ready');
	await picker.locator('em-emoji-picker input[type="search"]').fill(search);
	await picker.getByRole('button', { name: emoji, exact: true }).first().click();
	await expect(picker).toHaveCount(0);
}

/**
 * Records every request and socket the page opens to anything but the app's
 * own origin (the dev server, which proxies the chat server), so a test can
 * assert the app talks to no third party.
 */
export function recordOffsiteRequests(page: Page): string[] {
	const offsite: string[] = [];
	const origin = new URL('http://127.0.0.1:5173');
	const check = (url: string) => {
		const parsed = new URL(url);
		if (parsed.protocol === 'data:' || parsed.protocol === 'blob:') return;
		if (parsed.host !== origin.host) offsite.push(url);
	};
	page.on('request', (request) => check(request.url()));
	page.on('websocket', (socket) => check(socket.url()));
	return offsite;
}
