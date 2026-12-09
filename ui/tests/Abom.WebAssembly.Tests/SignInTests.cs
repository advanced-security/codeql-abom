using System.Net;
using System.Text;
using System.Text.Json;
using Abom.WebAssembly.Services;
using Bunit;
using Microsoft.AspNetCore.Components;
using Microsoft.Extensions.DependencyInjection;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>
/// With sign-in on, the page says who is signed in and under which role, and sends anyone the API
/// will not answer to sign in rather than showing empty pages that read as an empty estate.
/// </summary>
public class SignInTests : AbomTestContext
{
    // The account menu renders into the popover root, as the layout's does.
    private (IRenderedComponent<MudBlazor.MudPopoverProvider> Menu, IRenderedComponent<Shared.SignedIn> Bar) Account()
    {
        var menu = Render<MudBlazor.MudPopoverProvider>();
        var bar = Render<Shared.SignedIn>();
        bar.WaitForElement("[data-abom-account-avatar]").Click();
        menu.WaitForElement("[data-abom-account]");
        return (menu, bar);
    }

    [Fact]
    public void ASignedInPersonSeesWhoTheyAreTheirRoleAndWhatItLetsThemDo()
    {
        SignedInAs("operator", "abom/discovery-control");

        var (menu, _) = Account();

        var shown = menu.Find("[data-abom-account]").TextContent;
        Assert.Contains("Ada Lovelace", shown);
        Assert.Contains("ada@example.com", shown);
        Assert.Contains("operator", menu.Find("[data-abom-account-role]").TextContent);
        Assert.Contains("Start, pause and steer discovery", menu.Find("[data-abom-account-may]").TextContent);
        Assert.NotEmpty(menu.FindAll("[data-abom-sign-out]"));
    }

    // An administrator may do everything, which a list of every operation says less clearly.
    [Fact]
    public void TheMenuTellsAnAdministratorTheirRoleLetsThemDoEverything()
    {
        Answer("api/me", GitHubAdmin);

        var (menu, _) = Account();

        Assert.Contains("every operation ABOM has", menu.Find("[data-abom-account-may]").TextContent);
        Assert.Empty(menu.FindAll("[data-abom-account-may] li"));
    }

    [Fact]
    public void APersonWithNoRoleIsToldSo()
    {
        SignedInAs("");

        var (menu, _) = Account();

        Assert.Contains("No ABOM role", menu.Find("[data-abom-account-role]").TextContent);
    }

    // At this machine without sign-in there is nobody signed in, so nothing is shown.
    [Fact]
    public void WithoutSignInNoAccountIsShown()
    {
        Answer("api/me", """{"mode":"local","user":null,"may":[]}""");

        var cut = Render<Shared.SignedIn>();

        cut.WaitForAssertion(() => Assert.Contains(Sent, r => r.Url.EndsWith("api/me")));
        Assert.Empty(cut.FindAll("[data-abom-signed-in]"));
    }

    // A session ends once its person stops using it, and the page's own polling is not use: the page
    // reports what the person does, which it starts only once somebody is signed in.
    [Fact]
    public void WhatThePersonDoesIsReportedOnceSomebodyIsSignedIn()
    {
        SignedInAs("viewer");

        var bar = Render<Shared.SignedIn>();

        bar.WaitForAssertion(() => Assert.Single(JSInterop.Invocations["abomActivity.start"]));
    }

    [Fact]
    public void WithoutSignInNothingIsReported()
    {
        Answer("api/me", """{"mode":"local","user":null,"may":[]}""");

        var cut = Render<Shared.SignedIn>();

        cut.WaitForAssertion(() => Assert.Contains(Sent, r => r.Url.EndsWith("api/me")));
        Assert.Empty(JSInterop.Invocations["abomActivity.start"]);
    }

    [Fact]
    public void SigningOutEndsTheSessionAndLeaves()
    {
        SignedInAs("operator", "abom/discovery-control");
        AnswerWrite("auth/logout", "{}");
        var navigation = Services.GetRequiredService<NavigationManager>();
        navigation.NavigateTo("inventory");
        var (menu, _) = Account();

        menu.Find("[data-abom-sign-out]").Click();

        menu.WaitForAssertion(() => Assert.Contains(Sent, r => r.Method == "POST" && r.Url.EndsWith("auth/logout")));
        Assert.Equal("http://localhost/auth/?signin=signed-out", navigation.Uri);
    }

    // A session that did not end is not reported as one that did.
    [Fact]
    public void ASignOutThatFailedSaysSoAndStays()
    {
        SignedInAs("operator", "abom/discovery-control");
        RefuseWrite("auth/logout", HttpStatusCode.InternalServerError, "the session store is unavailable");
        var navigation = Services.GetRequiredService<NavigationManager>();
        navigation.NavigateTo("inventory");
        var (menu, bar) = Account();

        menu.Find("[data-abom-sign-out]").Click();

        bar.WaitForElement("[data-abom-account-avatar]").Click();
        menu.WaitForElement("[data-abom-sign-out-failed]");
        Assert.EndsWith("/inventory", navigation.Uri);
    }

    // Signed in with no role, every page would fail on its own; the page says why once instead.
    [Fact]
    public void AnAccountWithNoRoleSeesOneStateInsteadOfThePage()
    {
        SignedInAs("");

        var cut = Render<Shared.AccessState>(p => p.AddChildContent("<p data-the-page>page</p>"));

        cut.WaitForElement("[data-abom-no-role]");
        Assert.Empty(cut.FindAll("[data-the-page]"));
    }

    // Until ABOM has said who is asking, no page is drawn: one drawn first fetches figures the server
    // may refuse, and shows them as none.
    [Fact]
    public void NoPageIsDrawnUntilABOMHasSaidWhoIsAsking()
    {
        var release = Withhold("api/me");
        SignedInAs("operator", "abom/discovery-control");

        var cut = Render<Shared.AccessState>(p => p.AddChildContent("<p data-the-page>page</p>"));

        Assert.Empty(cut.FindAll("[data-the-page]"));
        release();
        cut.WaitForElement("[data-the-page]");
    }

    // Who is asking could not be read: no page is drawn, since one drawn without knowing your role
    // can show what it is refused as nothing, and you can ask again.
    [Fact]
    public void NoPageIsDrawnWhenWhoIsAskingCannotBeReadAndYouCanAskAgain()
    {
        Answer("api/me", """{"mode":"local","user":null,"may":[]}""");
        Fail("api/me", HttpStatusCode.ServiceUnavailable);

        var cut = Render<Shared.AccessState>(p => p.AddChildContent("<p data-the-page>page</p>"));

        cut.WaitForElement("[data-abom-access-unread]");
        Assert.Empty(cut.FindAll("[data-the-page]"));

        Recover("api/me");
        cut.Find("[data-abom-access-retry]").Click();
        cut.WaitForElement("[data-the-page]");
        Assert.Empty(cut.FindAll("[data-abom-access-unread]"));
    }

    // The server reads a GitHub role again before a change, so a control can change what you may do:
    // what the controls and the bar say next is the role that control was decided under.
    [Fact]
    public async Task ARoleAControlChangedIsWhatTheControlsAndTheBarSayNext()
    {
        SignedInAs("operator", "abom/declare-scope");
        var guarded = Render<Shared.Guarded>(p => p
            .Add(g => g.Operation, "abom/declare-scope").Add(g => g.Tip, "Declare it.")
            .Add(g => g.ChildContent, (string? refusal) => b => b.AddMarkupContent(0, $"<button data-refused=\"{refusal is not null}\">Declare</button>")));
        var bar = Render<Shared.SignedIn>();
        guarded.WaitForAssertion(() => Assert.Equal("False", guarded.Find("button").GetAttribute("data-refused")));
        bar.WaitForAssertion(() => Assert.Equal("operator", bar.Find("[data-abom-account-bar-role]").TextContent.Trim()));

        SignedInAs("viewer");
        RespondWrite("api/owned-scope/enumerate", HttpStatusCode.Forbidden,
            """{"status":403,"code":"role-too-low","detail":"vera holds the viewer role"}""");
        await Services.GetRequiredService<AbomApi>().EnumerateOwnedScopeAsync(Xunit.TestContext.Current.CancellationToken);

        guarded.WaitForAssertion(() =>
        {
            Assert.Equal("True", guarded.Find("button").GetAttribute("data-refused"));
            Assert.Contains("operator role", guarded.Find("[data-abom-tip]").GetAttribute("data-abom-tip"));
        });
        bar.WaitForAssertion(() => Assert.Equal("viewer", bar.Find("[data-abom-account-bar-role]").TextContent.Trim()));
    }

    // After a control your role may have changed, so who you are failing to read then refuses every
    // control that needs a role until it is read again. The page is not taken away: what you were
    // doing on it stays, and so does the bar you sign out from.
    [Fact]
    public async Task WhoYouAreFailingToReadAfterAControlKeepsThePageAndRefusesItsControls()
    {
        SignedInAs("operator", "abom/declare-scope");
        var page = Render<Shared.AccessState>(p => p.AddChildContent<Shared.Guarded>(g => g
            .Add(c => c.Operation, "abom/declare-scope").Add(c => c.Tip, "Declare it.")
            .Add(c => c.ChildContent, (string? refusal) => b => b.AddMarkupContent(0, $"<button data-refused=\"{refusal is not null}\">Declare</button>"))));
        var bar = Render<Shared.SignedIn>();
        page.WaitForAssertion(() => Assert.Equal("False", page.Find("[data-refused]").GetAttribute("data-refused")));
        bar.WaitForAssertion(() => Assert.Equal("operator", bar.Find("[data-abom-account-bar-role]").TextContent.Trim()));
        var drawn = page.FindComponent<Shared.Guarded>().Instance;

        Fail("api/me", HttpStatusCode.ServiceUnavailable);
        RespondWrite("api/owned-scope/enumerate", HttpStatusCode.OK, "{}");
        await Services.GetRequiredService<AbomApi>().EnumerateOwnedScopeAsync(Xunit.TestContext.Current.CancellationToken);

        page.WaitForAssertion(() =>
        {
            Assert.NotNull(page.Find("[data-abom-access-unread]"));
            Assert.Equal("True", page.Find("[data-refused]").GetAttribute("data-refused"));
            Assert.Contains("could not say who you are", page.Find("[data-refused]").Closest("[data-abom-tip]")!.GetAttribute("data-abom-tip"));
        });
        Assert.Same(drawn, page.FindComponent<Shared.Guarded>().Instance);
        Assert.Equal("operator", bar.Find("[data-abom-account-bar-role]").TextContent.Trim());

        Recover("api/me");
        SignedInAs("viewer");
        page.Find("[data-abom-access-retry]").Click();
        page.WaitForAssertion(() =>
        {
            Assert.Empty(page.FindAll("[data-abom-access-unread]"));
            Assert.Contains("operator role", page.Find("[data-refused]").Closest("[data-abom-tip]")!.GetAttribute("data-abom-tip"));
        });
        Assert.Same(drawn, page.FindComponent<Shared.Guarded>().Instance);
        bar.WaitForAssertion(() => Assert.Equal("viewer", bar.Find("[data-abom-account-bar-role]").TextContent.Trim()));
    }

    // A read-only tutorial holds back every change to data. Signing out changes none, so it is never held.
    [Fact]
    public async Task SigningOutIsPossibleDuringATutorial()
    {
        SignedInAs("operator");
        RespondWrite("auth/logout", HttpStatusCode.NoContent, "");
        var tutorial = Services.GetRequiredService<TutorialService>();
        await tutorial.InitializeAsync();
        await tutorial.StartAsync("orientation");
        Assert.True(tutorial.IsReadOnly);

        var (_, problem) = await Services.GetRequiredService<AbomApi>().SignOutAsync(Xunit.TestContext.Current.CancellationToken);

        Assert.Null(problem);
        Assert.Contains(Sent, r => r.Method == "POST" && r.Url.EndsWith("auth/logout", StringComparison.Ordinal));
    }

    // Asked who you are after signing out, ABOM would answer that you must sign in, and the
    // interface would go straight back to the provider.
    [Fact]
    public async Task SigningOutDoesNotAskWhoYouAreAgain()
    {
        SignedInAs("operator");
        await Services.GetRequiredService<RoleService>().MeAsync();
        var asked = Sent.Count(r => r.Url.EndsWith("api/me", StringComparison.Ordinal));

        await Services.GetRequiredService<AbomApi>().SignOutAsync(Xunit.TestContext.Current.CancellationToken);

        Assert.Equal(asked, Sent.Count(r => r.Url.EndsWith("api/me", StringComparison.Ordinal)));
    }

    private static string GitHubAdmin => """
        {"mode":"signed-in","user":{"id":"https://github.com#583231","name":"The Octocat","username":"octocat","role":"admin",
          "claimed":["acme","acme:owners"],"grants":[{"by":"acme","role":"viewer"},{"by":"acme:owners","role":"admin"}],
          "provider":"GitHub","expires":"2026-11-25T20:00:00Z"},
         "may":["abom/declare-scope","abom/configure"],"needs":{"abom/declare-scope":"operator","abom/configure":"admin"},
        """ + MeWordsAndRanks + "}";

    // The bar says who is signed in, by the name the provider knows them by, and under which role,
    // without opening anything: initials alone did not tell a person the account was theirs.
    [Fact]
    public void TheBarSaysWhoIsSignedInAndUnderWhichRole()
    {
        Answer("api/me", GitHubAdmin);

        var bar = Render<Shared.SignedIn>();

        Assert.Equal("octocat", bar.WaitForElement("[data-abom-account-login]").TextContent.Trim());
        Assert.Equal("admin", bar.Find("[data-abom-account-bar-role]").TextContent.Trim());
    }

    // Settings says who you are to ABOM: the account and who vouched for it, the role and what
    // granted it, what the role lets you do, when the session ends, and that ABOM reads GitHub as
    // its App rather than as you.
    [Fact]
    public void SettingsSaysWhoYouAreToABOM()
    {
        Answer("api/me", GitHubAdmin);
        var app = new Models.AccountIdentity { Authenticated = true, Login = "abom-acme[bot]", Host = "github.com", IdentityBy = "app", ReadByApp = true };

        var cut = Render<Shared.WhoYouAre>(p => p.Add(x => x.Reader, app));

        var you = cut.WaitForElement("[data-abom-you='signed-in']").TextContent;
        Assert.Contains("The Octocat", you);
        Assert.Contains("octocat", you);
        Assert.Contains("GitHub", cut.Find("[data-abom-you-provider]").TextContent);
        Assert.Contains("admin", cut.Find("[data-abom-you-role]").TextContent);
        var granted = cut.FindAll("[data-abom-you-grant]").Select(g => g.TextContent.Trim()).ToList();
        Assert.Equal(["owner of acme: admin", "member of acme: viewer"], granted);
        Assert.Contains("the highest applies", cut.Find("[data-abom-you-granted]").TextContent);
        Assert.Contains("every operation", cut.Find("[data-abom-you-may]").TextContent);
        Assert.NotEmpty(cut.FindAll("[data-abom-you-expires]"));
        Assert.Contains("its own GitHub App, abom-acme[bot]", you);
    }

    // What each operation lets you do is worded by the server's registry, which the interface keeps no
    // copy of, so an operation the server adds is never shown by its raw name.
    [Fact]
    public void WhatARoleAllowsIsSaidInTheServersWords()
    {
        Answer("api/me", """
            {"mode":"signed-in","user":{"id":"https://github.com#1","name":"","username":"vera","role":"viewer",
              "claimed":["acme"],"grants":[{"by":"acme","role":"viewer"}],"provider":"GitHub"},
             "may":["abom/saved-view"],"needs":{"abom/saved-view":"viewer","abom/declare-scope":"operator"},
             "words":{"abom/saved-view":"Keep views by name","abom/declare-scope":"Say which accounts are yours"},
             "ranks":{"viewer":1,"analyst":2,"operator":3,"admin":4}}
            """);

        var cut = Render<Shared.WhoYouAre>();

        Assert.Contains("Keep views by name", cut.WaitForElement("[data-abom-you-may]").TextContent);
        Assert.Contains("Say which accounts are yours (operator)", cut.Find("[data-abom-you-needs]").TextContent);
    }

    // Below admin, what the role allows is listed, and what it does not is named with the role it needs.
    [Fact]
    public void ARoleBelowAdminSaysWhatNeedsAHigherOne()
    {
        Answer("api/me", """
            {"mode":"signed-in","user":{"id":"https://github.com#1","name":"","username":"vera","role":"viewer",
              "claimed":["acme"],"grants":[{"by":"acme","role":"viewer"}],"provider":"GitHub"},
             "may":["abom/saved-view"],"needs":{"abom/saved-view":"viewer","abom/declare-scope":"operator","abom/configure":"admin"},
            """ + MeWordsAndRanks + "}");

        var cut = Render<Shared.WhoYouAre>();

        Assert.Contains("Save named views", cut.WaitForElement("[data-abom-you-may]").TextContent);
        var higher = cut.Find("[data-abom-you-needs]").TextContent;
        Assert.Contains("Declare the accounts ABOM covers (operator)", higher);
        Assert.Contains("Change how ABOM is configured (admin)", higher);
        Assert.DoesNotContain("Save named views", higher);
    }

    // An identity provider's app roles and groups are its own words, and are shown as they came.
    [Fact]
    public void WhatAnIdentityProviderGrantedIsShownInItsWords()
    {
        Answer("api/me", """
            {"mode":"signed-in","may":[],"user":{"id":"https://idp.example#s1","name":"Ada Lovelace","role":"operator",
             "grants":[{"by":"ABOM.Operator","role":"operator"}],"provider":"login.example.com"}}
            """);

        var cut = Render<Shared.WhoYouAre>();

        Assert.Equal("ABOM.Operator: operator", cut.WaitForElement("[data-abom-you-grant]").TextContent.Trim());
        Assert.Contains("login.example.com", cut.Find("[data-abom-you-provider]").TextContent);
    }

    // With sign-in off ABOM cannot tell who you are, so Settings says whose account changes are recorded under.
    [Fact]
    public void WithoutSignInSettingsSaysOnlyThisMachineReachesIt()
    {
        Answer("api/me", """{"mode":"local","user":null,"may":[]}""");

        var cut = Render<Shared.WhoYouAre>();

        var local = cut.WaitForElement("[data-abom-you='local']").TextContent;
        Assert.Contains("Sign-in is off", local);
        Assert.Contains("only on this machine's loopback address", local);
        Assert.Contains("recorded under the GitHub account ABOM verified", local);
        Assert.DoesNotContain("Anybody", local);
    }

    // Unread is not nobody: Settings says it could not tell, rather than that sign-in is off.
    [Fact]
    public void WhoYouAreUnreadIsSaidToBeUnknown()
    {
        Refuse("api/me", HttpStatusCode.InternalServerError, "the store is unavailable");

        var cut = Render<Shared.WhoYouAre>();

        cut.WaitForElement("[data-abom-you='unknown']");
        Assert.Empty(cut.FindAll("[data-abom-you='local']"));
    }

    // Who you are could not be read when the bar was drawn, and is read later: what the person does is
    // reported from then on, or a session in use would end as idle.
    [Fact]
    public async Task ASessionReadOnlyAfterAFailureStillHasItsUseReported()
    {
        Refuse("api/me", HttpStatusCode.InternalServerError, "the store is unavailable");
        var bar = Render<Shared.SignedIn>();
        bar.WaitForAssertion(() => Assert.Contains(Sent, r => r.Url.EndsWith("api/me", StringComparison.Ordinal)));
        Assert.Empty(JSInterop.Invocations["abomActivity.start"]);

        Recover("api/me");
        Answer("api/me", GitHubAdmin);
        await Services.GetRequiredService<RoleService>().RefreshAsync();

        bar.WaitForAssertion(() => Assert.Single(JSInterop.Invocations["abomActivity.start"]));
    }

    // An API answer that says to sign in takes the browser to ABOM's own sign-in page, the one it
    // names, remembering where it was. Never to the provider: the interface asks by itself, and a
    // session that ended unused or signed out would be signed straight back in with nobody there.
    [Theory]
    [InlineData("/auth/?signin=idle", "/auth/?signin=idle&return=%2Finventory%3Ftab%3Dcoverage")]
    [InlineData("/auth/", "/auth/?return=%2Finventory%3Ftab%3Dcoverage")]
    [InlineData("/auth/login", "/auth/?return=%2Finventory%3Ftab%3Dcoverage")]
    [InlineData("https://evil.example/auth/", "/auth/?return=%2Finventory%3Ftab%3Dcoverage")]
    [InlineData("//evil.example/auth/", "/auth/?return=%2Finventory%3Ftab%3Dcoverage")]
    public async Task AnAnswerThatSaysToSignInGoesToABOMsSignInPage(string login, string want)
    {
        var navigation = Services.GetRequiredService<NavigationManager>();
        navigation.NavigateTo("inventory?tab=coverage");
        var body = JsonSerializer.Serialize(new { type = "urn:abom:problem:sign-in-required", status = 401, code = "sign-in-required", detail = "sign in to use ABOM", login });
        using var client = new HttpClient(new SignInRequestHandler(navigation)
        {
            InnerHandler = new Respond(HttpStatusCode.Unauthorized, body),
        }) { BaseAddress = new Uri("http://localhost/") };

        using var response = await client.GetAsync("api/summary", Xunit.TestContext.Current.CancellationToken);

        Assert.Equal(HttpStatusCode.Unauthorized, response.StatusCode);
        Assert.Equal("http://localhost" + want, navigation.Uri);
    }

    // A refusal that is not about signing in is the page's to explain, not a reason to leave it.
    [Fact]
    public async Task AnyOtherRefusalStaysOnThePage()
    {
        var navigation = Services.GetRequiredService<NavigationManager>();
        navigation.NavigateTo("inventory");
        using var client = new HttpClient(new SignInRequestHandler(navigation)
        {
            InnerHandler = new Respond(HttpStatusCode.Unauthorized, """{"type":"urn:abom:problem:unauthorized","status":401,"code":"unauthorized","detail":"the token was refused"}"""),
        }) { BaseAddress = new Uri("http://localhost/") };

        using var response = await client.GetAsync("api/summary", Xunit.TestContext.Current.CancellationToken);

        Assert.EndsWith("/inventory", navigation.Uri);
    }

    private sealed class Respond(HttpStatusCode status, string body) : HttpMessageHandler
    {
        protected override async Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            await Task.Yield();
            return new HttpResponseMessage(status) { Content = new StringContent(body, Encoding.UTF8, "application/json") };
        }
    }
}
