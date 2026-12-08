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
    private static string SignedIn(int left) => """
        {"mode":"signed-in","user":{"id":"https://github.com#583231","name":"The Octocat","username":"octocat","role":"viewer",
          "claimed":["acme/abom-viewers"],"grants":[{"by":"acme/abom-viewers","role":"viewer"}],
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
