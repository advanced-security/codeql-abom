import { test, expect } from '@playwright/test';

// The interface with sign-in on. Who signs in is chosen on the test issuer's page, by the person's
// subject: vera is a viewer, otto an operator and ada an administrator.

const issuer = `http://127.0.0.1:${process.env.ABOM_E2E_ISSUER_PORT ?? '9431'}`;

async function signIn(page, person, address = '/') {
    await page.goto(address);
    await page.locator(`[data-person="${person}"]`).click();
    await expect(page.locator('[data-abom-account-login]')).toHaveText(`${person}@example.test`);
}

// Opening ABOM without a session goes straight to the provider: nothing of ABOM is drawn first,
// because drawn for nobody every figure is refused and reads as none.
test('opening ABOM without a session draws nothing of it before signing in', async ({ page }) => {
    const served = [];
    page.on('response', (r) => {
        const url = new URL(r.url());
        if (url.origin !== issuer) served.push(`${r.status()} ${url.pathname}`);
    });

    await page.goto('/inventory?unit=workflows');

    await expect(page.locator('[data-person]').first()).toBeVisible();
    expect(new URL(page.url()).origin).toBe(issuer);
    expect(served.filter((s) => !s.startsWith('302 ')), 'ABOM served something before sign-in').toEqual([]);
});

test('signing in returns to where you were, and the bar says who you are and your role', async ({ page }) => {
    await page.goto('/settings?tab=you');
    await page.locator('[data-person="otto"]').click();

    await expect(page).toHaveURL(/\/settings\?tab=you$/);
    await expect(page.locator('[data-abom-account-login]')).toHaveText('otto@example.test');
    await expect(page.locator('[data-abom-account-bar-role]')).toHaveText('operator');
});

// A viewer is offered what needs a higher role disabled, with the role named, rather than refused on press.
test('a viewer sees the controls a viewer cannot use disabled, naming the role they need', async ({ page }) => {
    await signIn(page, 'vera', '/settings?tab=accounts');

    for (const control of ['[data-abom-check]', '[data-abom-save]']) {
        await expect(page.locator(control)).toBeDisabled();
        await expect(page.locator('[data-abom-tip]').filter({ has: page.locator(control) }))
            .toHaveAttribute('data-abom-tip', /operator role/);
    }

    await page.goto('/settings');
    await expect(page.locator('[data-abom-run]')).toBeDisabled();
    await expect(page.locator('[data-abom-crawl-toggle]')).toBeDisabled();
    await expect(page.locator('[data-abom-tip]').filter({ has: page.locator('[data-abom-run]') }))
        .toHaveAttribute('data-abom-tip', /operator role/);
});

// Signing out stays signed out: the page that says so does not sign straight back in through a
// provider that still remembers you.
test('signing out lands on a page that says so, and stays there', async ({ page }) => {
    await signIn(page, 'otto');

    await page.locator('[data-abom-account-avatar]').click();
    await page.locator('[data-abom-sign-out]').click();

    await expect(page).toHaveURL(/\/auth\/\?signin=signed-out$/);
    await expect(page.locator('[data-abom-signin]')).toContainText('You signed out.');
    // Loaded again, the page still says so rather than signing straight back in.
    await page.reload();
    await expect(page).toHaveURL(/\/auth\/\?signin=signed-out$/);
    await expect(page.locator('[data-abom-signin]')).toContainText('You signed out.');
    expect((await page.request.get('/api/me')).status()).toBe(401);
});

// A page whose session ends while it is open goes to ABOM's sign-in page, which waits for the person:
// never to the provider, which can sign straight back in with nobody there. Signing out in one tab
// ends the session in every other.
test('a page whose session ended elsewhere lands on ABOM\'s sign-in page, and stays there', async ({ page, context }) => {
    await signIn(page, 'vera', '/settings?tab=you');
    const other = await context.newPage();
    await other.goto('/');
    await other.locator('[data-abom-account-avatar]').click();
    await other.locator('[data-abom-sign-out]').click();
    await expect(other).toHaveURL(/\/auth\/\?signin=signed-out$/);

    await page.locator('a[href="/inventory"]').first().click();

    await expect(page).toHaveURL(/\/auth\/\?return=%2Finventory/);
    expect(new URL(page.url()).origin).not.toBe(issuer);
    await expect(page.locator('[data-abom-signin]')).toContainText('Sign in to continue');
    await expect(page.getByRole('link', { name: /Sign in with/ })).toHaveAttribute('href', /return=%2Finventory/);
    expect((await page.request.get('/api/me')).status()).toBe(401);
});

// A session ends once its person stops using it, and only what they do keeps it, never the page's own
// polling: a page left alone reports nothing, and a press is reported.
test('what the person does keeps the session, and a page left alone reports nothing', async ({ page }) => {
    await signIn(page, 'vera');
    const reported = [];
    page.on('request', (r) => {
        if (new URL(r.url()).pathname === '/auth/activity') reported.push(r.method());
    });

    await page.waitForTimeout(3_000);
    expect(reported, 'a page left alone reported use').toEqual([]);

    // A modifier on its own, as a shortcut to the system begins, is not the person using ABOM.
    for (const key of ['Shift', 'Meta', 'Control', 'Alt']) await page.keyboard.press(key);
    await page.waitForTimeout(500);
    expect(reported, 'a modifier pressed alone was reported as use').toEqual([]);

    const answered = page.waitForResponse((r) => new URL(r.url()).pathname === '/auth/activity');
    await page.locator('[data-abom-account-avatar]').click();
    expect((await answered).status()).toBe(204);
    expect(reported).toEqual(['POST']);
});
