import { test, expect, ready, on } from '../harness.mjs';

// The marks and a session are drawn only by a server given a query directory. `make e2e-corpus`
// serves the corpus pack, built by replaying the sessions recorded in testdata/corpus/scenario, so
// what is asserted here is what the server serves; every test skips against a server without one.

async function served(request, baseURL, path) {
    const res = await request.get(`${baseURL}${path}`);
    expect(res.ok(), `the server answered ${path}`).toBeTruthy();
    return await res.json();
}

async function workingCopies(request, baseURL) {
    return (await served(request, baseURL, '/api/queries')).queries.filter((q) => q.working);
}

test.describe('authoring', () => {
    // A mark is served, never computed in the browser, so the page draws exactly the states the
    // server sent, each with a name a screen reader can say.
    test('a custom catalog row draws the marks it was served, each named', on('/codeql?tab=catalog'), async ({
        page, request, baseURL,
    }) => {
        const working = await workingCopies(request, baseURL);
        test.skip(working.length === 0, 'this server was given no query directory');

        await page.setViewportSize({ width: 1280, height: 900 });
        await page.goto('/codeql?tab=catalog');
        await ready(page);
        await expect(page.locator('[data-abom-queries-table] [data-abom-steps]')).toHaveCount(working.length);

        const drawn = await page.evaluate(() => [...document.querySelectorAll('[data-abom-steps]')].flatMap((strip) => {
            const id = strip.closest('tr').querySelector('[data-abom-query-id]').textContent.trim();
            return [...strip.querySelectorAll('[data-abom-step]')].map((mark) => ({
                mark: `${id} ${mark.getAttribute('data-abom-step')} ${mark.getAttribute('data-abom-step-state')}`,
                named: (mark.getAttribute('aria-label') ?? '').trim().length > 0,
            }));
        }));
        const want = working.flatMap((q) => q.steps.map((s) => `${q.queryId} ${s.step} ${s.state}`)).sort();
        expect(drawn.map((d) => d.mark).sort(), 'the marks drawn against the marks served').toEqual(want);
        expect(drawn.filter((d) => !d.named).map((d) => d.mark), 'marks with no name').toEqual([]);
    });

    // Both directions of the link: a catalog row names the requests about it, and each opens the
    // request's own row.
    test('a catalog row opens the request that asked for its query', on('/codeql?tab=catalog', '/codeql?tab=requests'), async ({
        page, request, baseURL,
    }) => {
        const asked = (await workingCopies(request, baseURL)).find((q) => q.requests.length > 0);
        test.skip(!asked, 'no query in this server\'s directory was asked for');

        await page.goto(`/codeql?tab=catalog&query=${encodeURIComponent(asked.queryId)}`);
        await ready(page);
        const link = page.locator(`[data-abom-query-request="${asked.requests[0]}"]`);
        await expect(link).toBeVisible();
        await link.click();

        await expect(page).toHaveURL(new RegExp(`tab=requests&request=${asked.requests[0]}$`));
        await expect(page.locator(`[data-abom-request-open="${asked.requests[0]}"]`)).toBeVisible();
    });

    // A session needs no agent to be drawn, and what it was refused is the security record, so
    // it is read with the reason the agent was given, at the width the grid is held to.
    test('a worked request shows its steps, its session, what was refused and the tree printed', on('/codeql?tab=requests'), async ({
        page, request, baseURL,
    }) => {
        const requests = (await served(request, baseURL, '/api/query-requests')).requests;
        let worked;
        let sessions = [];
        for (const r of requests) {
            sessions = (await served(request, baseURL, `/api/query-requests/${r.rowId}/sessions`)).sessions;
            if (sessions.length) {
                worked = r;
                break;
            }
        }
        test.skip(!worked, 'no request on this server has a session');
        const trees = (await served(request, baseURL, `/api/query-requests/${worked.rowId}/asts`)).asts;

        await page.setViewportSize({ width: 1280, height: 900 });
        await page.goto(`/codeql?tab=requests&request=${worked.rowId}`);
        await ready(page);
        const open = page.locator(`[data-abom-request-open="${worked.rowId}"]`);
        await expect(open).toBeVisible();
        await expect(open.locator('[data-abom-request-step]')).toHaveCount(worked.steps.length);
        await expect(open.locator('[data-abom-session]')).toHaveCount(sessions.length);
        const session = sessions[0];
        const card = open.locator(`[data-abom-session="${session.rowId}"]`);
        await expect(card.locator('[data-abom-session-duration]')).toBeVisible();
        await expect(card.locator('[data-abom-session-credits]')).not.toContainText('ABOM');

        // One detail at a time, inside the card: a running session opens on its events already.
        const events = card.locator('[data-abom-session-timeline]');
        if (await events.getAttribute('aria-selected') !== 'true') await events.click();
        await expect(card.locator('[data-abom-audit-count]')).toContainText(`of ${session.events} events`);
        const printed = trees.filter((t) => t.sessionId === session.rowId);
        if (printed.length) {
            await card.locator('[data-abom-session-tab="trees"]').click();
            await expect(card.locator('[data-abom-session-panel="trees"]')).toBeVisible();
            await expect(card.locator('[data-abom-ast-show]')).toHaveCount(printed.length);
            await card.locator('[data-abom-ast-show]').first().click();
            await expect(card.locator('[data-abom-ast-body]')).not.toBeEmpty();
        }

        const over = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
        expect(over, 'the open request scrolls wider than the window').toBeLessThanOrEqual(0);

        // What a session was refused is the security record: the card counts what the server kept,
        // and opens the Audit log on those calls, each read with the reason the agent was given.
        if (session.refused > 0) {
            const refusals = await served(request, baseURL,
                `/api/authoring-events?session=${session.rowId}&decision=refused`);
            const link = card.locator('[data-abom-session-refused]');
            await expect(link).toHaveText(`${session.refused} refused`);
            await link.click();
            await ready(page);
            await expect(page.locator('[data-abom-event][data-abom-decision="refused"]'))
                .toHaveCount(refusals.items.length);
        }
    });

    // A file reads as the file: one numbered row per line. Razor trims the newline each line
    // carries, so only the stylesheet keeps them apart, and no component test can see that.
    test('a component opens with one row per line of the file', on('/codeql?tab=catalog'), async ({
        page, request, baseURL,
    }) => {
        const working = await workingCopies(request, baseURL);
        test.skip(working.length === 0, 'this server was given no query directory');

        await page.setViewportSize({ width: 1440, height: 900 });
        await page.goto('/codeql?tab=catalog');
        await ready(page);
        await page.locator('[data-abom-query-components]').first().click();
        await page.locator('[data-abom-component-role="query"] .mud-treeview-item-content').first().click();
        const lines = page.locator('[data-abom-component-view] .abom-line');
        await expect(lines.nth(2)).toBeVisible();

        const tops = await lines.evaluateAll((all) => all.slice(0, 3).map((l) => l.getBoundingClientRect().top));
        expect(tops[1], 'the second line sits below the first').toBeGreaterThan(tops[0]);
        expect(tops[2], 'the third line sits below the second').toBeGreaterThan(tops[1]);
    });

    // However narrow the dialog, the head is one row: the path gives way, never the copy button.
    test('a component file head keeps its copy button on the path row at 600px', on('/codeql?tab=catalog'), async ({
        page, request, baseURL,
    }) => {
        const working = await workingCopies(request, baseURL);
        test.skip(working.length === 0, 'this server was given no query directory');

        await page.setViewportSize({ width: 600, height: 900 });
        await page.goto('/codeql?tab=catalog');
        await ready(page);
        await page.locator('[data-abom-query-components]').first().click();
        // The widest head the pack draws: a test's expected results, under the longest path.
        await page.locator('[data-abom-component-role="expected"] .mud-treeview-item-content').first().click();
        const head = page.locator('.abom-components-viewhead');
        const copy = head.getByRole('button', { name: 'Copy the file' });
        await expect(copy).toBeVisible();

        const path = await head.locator('.abom-path').first().boundingBox();
        const button = await copy.boundingBox();
        expect(button.y, 'the copy button starts above the path row ends').toBeLessThan(path.y + path.height);
        expect(button.y + button.height, 'the copy button ends below the path row starts').toBeGreaterThan(path.y);
        const box = await head.boundingBox();
        expect(button.x + button.width, 'the copy button is inside the head').toBeLessThanOrEqual(box.x + box.width + 1);
    });
});
