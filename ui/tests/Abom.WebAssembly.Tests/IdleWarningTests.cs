using Bunit;
using Microsoft.AspNetCore.Components;
using Microsoft.Extensions.DependencyInjection;
using MudBlazor;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>
/// A session ends once nobody uses it, so a minute before that the page asks whether anybody is still
/// there, rather than leaving the person to find out from the sign-in page.
/// </summary>
public sealed class IdleWarningTests : AbomTestContext
{
    private static string SignedIn(int left, string role = "viewer") => """
        {"mode":"signed-in","user":{"id":"https://github.com#583231","name":"The Octocat","username":"octocat","role":"
        """.TrimEnd() + role + """
        ","claimed":["acme/abom-viewers"],"grants":[{"by":"acme/abom-viewers","role":"viewer"}],
          "provider":"GitHub","expires":"2026-11-25T20:00:00Z"},
         "may":[],"needs":{},"idle":{"leftSeconds":
        """ + left + """
        ,"limitSeconds":900},
        """ + MeWordsAndRanks + "}";

    private IRenderedComponent<MudDialogProvider> Show(string me)
    {
        Answer("api/me", me);
        var dialogs = Render<MudDialogProvider>();
        // Read back often, so a test sees what a person would within seconds.
        Render<Shared.IdleWarning>(p => p.Add(w => w.Recheck, TimeSpan.FromMilliseconds(100)));
        return dialogs;
    }

    [Fact]
    public void AMinuteBeforeTheSessionEndsUnusedItAsksWhetherAnybodyIsStillThere()
    {
        var dialogs = Show(SignedIn(42));

        dialogs.WaitForAssertion(() =>
        {
            Assert.Contains("Are you still there?", dialogs.Markup);
            Assert.Matches(@"ends in 0:[34]\d", dialogs.Find("[data-abom-idle-left]").TextContent);
        });
    }

    [Fact]
    public void WithMoreThanAMinuteLeftItAsksNothing()
    {
        var dialogs = Show(SignedIn(600));

        dialogs.WaitForAssertion(() => Assert.Contains(Sent, r => r.Url.EndsWith("api/me", StringComparison.Ordinal)));
        Assert.Empty(dialogs.FindAll("[data-abom-idle-left]"));
    }

    // At this machine without sign-in there is no session to end.
    [Fact]
    public void WithoutSignInItAsksNothing()
    {
        var dialogs = Show("""{"mode":"local","user":null,"may":[]}""");

        dialogs.WaitForAssertion(() => Assert.Contains(Sent, r => r.Url.EndsWith("api/me", StringComparison.Ordinal)));
        Assert.Empty(dialogs.FindAll("[data-abom-idle-left]"));
    }

    // Staying is use, as anything else the person does is: it is said to the server, and once the
    // server says the session has its time back, the question goes away.
    [Fact]
    public void StayingSignedInCountsAsUseAndPutsTheQuestionAway()
    {
        var dialogs = Show(SignedIn(30));
        dialogs.WaitForElement("[data-abom-idle-stay]");
        Answer("api/me", SignedIn(900));
        AnswerWrite("auth/activity", "{}");

        dialogs.Find("[data-abom-idle-stay]").Click();

        dialogs.WaitForAssertion(() =>
        {
            Assert.Contains(Sent, r => r.Method == "POST" && r.Url.EndsWith("auth/activity", StringComparison.Ordinal));
            Assert.Empty(dialogs.FindAll("[data-abom-idle-left]"));
        });
    }

    // Use somewhere else, in another tab, also gives the session its time back, and the question goes
    // away without anybody answering it here.
    [Fact]
    public void UseElsewherePutsTheQuestionAway()
    {
        var dialogs = Show(SignedIn(55));
        dialogs.WaitForElement("[data-abom-idle-left]");

        Answer("api/me", SignedIn(890));

        dialogs.WaitForAssertion(() => Assert.Empty(dialogs.FindAll("[data-abom-idle-left]")));
    }

    // While it asks, the page counts nothing but the answer as use; once it stops, everything does again.
    [Fact]
    public void WhileItAsksThePageCountsOnlyTheAnswerAsUse()
    {
        var dialogs = Show(SignedIn(30));
        dialogs.WaitForElement("[data-abom-idle-stay]");
        dialogs.WaitForAssertion(() => Assert.Contains(JSInterop.Invocations["abomActivity.asking"],
            i => i.Arguments.SequenceEqual(new object?[] { true })));

        Answer("api/me", SignedIn(900));

        dialogs.WaitForAssertion(() => Assert.Equal(false, JSInterop.Invocations["abomActivity.asking"][^1].Arguments[0]));
    }

    // The server counts what is left in whole seconds, so under one it says none while the session
    // lives on. That is waited out, not asked about as fast as the page can ask.
    [Fact]
    public void WithNoWholeSecondLeftItWaitsRatherThanAskingAgainAtOnce()
    {
        var dialogs = Show(SignedIn(0));
        dialogs.WaitForElement("[data-abom-idle-left]");

        Thread.Sleep(500);

        Assert.InRange(Sent.Count(r => r.Url.EndsWith("api/me", StringComparison.Ordinal)), 1, 2);
    }

    // Taken off the page while it asks, it leaves the page counting input as use again: otherwise
    // nothing anybody did would keep the session, and it would end under them.
    [Fact]
    public async Task TakenAwayWhileItAsksThePageCountsInputAgain()
    {
        Answer("api/me", SignedIn(30));
        var dialogs = Render<MudDialogProvider>();
        Render<Shared.IdleWarning>(p => p.Add(w => w.Recheck, TimeSpan.FromMilliseconds(100)));
        dialogs.WaitForAssertion(() => Assert.Equal(true, JSInterop.Invocations["abomActivity.asking"][^1].Arguments[0]));

        await DisposeComponentsAsync();

        Assert.Equal(false, JSInterop.Invocations["abomActivity.asking"][^1].Arguments[0]);
    }

    // Staying that failed says so, and the question stays to be answered again: the person asked to stay,
    // and nothing else would tell them their session may still end.
    [Fact]
    public void StayingThatFailedSaysSoAndAsksAgain()
    {
        var dialogs = Show(SignedIn(30));
        dialogs.WaitForElement("[data-abom-idle-stay]");
        RefuseWrite("auth/activity", System.Net.HttpStatusCode.InternalServerError, "the store is unavailable");

        dialogs.Find("[data-abom-idle-stay]").Click();

        dialogs.WaitForAssertion(() =>
        {
            Assert.Contains("could not keep your session", dialogs.Find("[data-abom-idle-stay-failed]").TextContent);
            Assert.NotEmpty(dialogs.FindAll("[data-abom-idle-stay]"));
        });
    }

    // A sign-out that failed says so, rather than leaving the question open as if nothing was pressed.
    [Fact]
    public void ASignOutThatFailedSaysSo()
    {
        var dialogs = Show(SignedIn(20));
        dialogs.WaitForElement("[data-abom-idle-sign-out]");
        RefuseWrite("auth/logout", System.Net.HttpStatusCode.InternalServerError, "the store is unavailable");

        dialogs.Find("[data-abom-idle-sign-out]").Click();

        dialogs.WaitForAssertion(() => Assert.Contains("could not end the session",
            dialogs.Find("[data-abom-idle-sign-out-failed]").TextContent));
    }

    // A read of who you are is news to everything that shows your role: reads now read a role again, so
    // one GitHub changed reaches the bar and the controls without waiting for a change the old role may
    // not allow.
    [Fact]
    public async Task WhatItReadsOfYouReachesEverythingThatShowsYourRole()
    {
        Answer("api/me", SignedIn(30));
        var roles = Services.GetRequiredService<Services.RoleService>();
        Assert.Equal("viewer", (await roles.MeAsync())?.User?.Role);
        var told = 0;
        roles.Changed += () => told++;
        Answer("api/me", SignedIn(30, role: "operator"));

        var dialogs = Render<MudDialogProvider>();
        Render<Shared.IdleWarning>(p => p.Add(w => w.Recheck, TimeSpan.FromMilliseconds(100)));

        dialogs.WaitForAssertion(() =>
        {
            Assert.Equal("operator", roles.MeAsync().GetAwaiter().GetResult()?.User?.Role);
            Assert.True(told > 0, "nothing showing a role was told it changed");
        });
    }

    [Fact]
    public void SigningOutFromTheQuestionEndsTheSession()
    {
        var dialogs = Show(SignedIn(20));
        dialogs.WaitForElement("[data-abom-idle-sign-out]");
        AnswerWrite("auth/logout", "{}");

        dialogs.Find("[data-abom-idle-sign-out]").Click();

        var navigation = Services.GetRequiredService<NavigationManager>();
        dialogs.WaitForAssertion(() =>
        {
            Assert.Contains(Sent, r => r.Method == "POST" && r.Url.EndsWith("auth/logout", StringComparison.Ordinal));
            Assert.EndsWith("auth/?signin=signed-out", navigation.Uri);
        });
    }
}
