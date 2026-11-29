using Bunit;
using Microsoft.AspNetCore.Components;
using Microsoft.Extensions.DependencyInjection;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>Settings is in tabs addressed by <c>?tab=</c>, so a link and a reload land where they were.</summary>
public class SettingsTabsTests : AbomTestContext
{
    private NavigationManager Nav => Services.GetRequiredService<NavigationManager>();

    private static string? Selected(IRenderedComponent<Pages.Settings> cut) =>
        cut.FindAll("[data-abom-tab]").SingleOrDefault(t => t.GetAttribute("aria-selected") == "true")
            ?.GetAttribute("data-abom-tab");

    private static bool Shown(IRenderedComponent<Pages.Settings> cut, string panel) =>
        cut.FindAll($"[data-abom-settings-panel='{panel}']") is { Count: 1 } found && !found[0].HasAttribute("hidden");

    // Discovery is what you come back to most, so a bare address opens it.
    [Fact]
    public void SettingsOpensOnDiscovery()
    {
        var cut = Render<Pages.Settings>();

        Assert.Equal("discovery", Selected(cut));
        Assert.True(Shown(cut, "discovery"));
        Assert.False(Shown(cut, "accounts"));
        Assert.Empty(cut.FindAll("[data-abom-settings-panel='data']"));
    }

    [Theory]
    [InlineData("accounts")]
    [InlineData("code-scanning")]
    [InlineData("agent-sessions")]
    [InlineData("data")]
    [InlineData("you")]
    public void ATabInTheAddressIsTheOneInView(string tab)
    {
        var cut = RenderSettings(tab);

        Assert.Equal(tab, Selected(cut));
        Assert.True(Shown(cut, tab));
        Assert.Single(cut.FindAll("[data-abom-settings-panel]:not([hidden])"));
    }

    [Fact]
    public void AnUnknownTabOpensDiscovery()
    {
        var cut = RenderSettings("nonsense");

        Assert.Equal("discovery", Selected(cut));
    }

    // Choosing a tab replaces the address entry, so Back leaves Settings rather than stepping through tabs.
    [Fact]
    public void ChoosingATabPutsItInTheAddress()
    {
        var cut = Render<Pages.Settings>();

        cut.Find("[data-abom-tab='data']").Click();

        Assert.EndsWith("/settings?tab=data", Nav.Uri);
        Assert.Equal("data", Selected(cut));
        Assert.True(Shown(cut, "data"));
    }

    // Every tab says what it holds before it is pressed.
    [Fact]
    public void EveryTabSaysWhatItHolds()
    {
        var cut = Render<Pages.Settings>();

        Assert.All(cut.FindAll("[data-abom-tab]"), t => Assert.False(string.IsNullOrWhiteSpace(t.Closest("[data-abom-tip]")?.GetAttribute("data-abom-tip"))));
    }

    private const string Unsigned = """
        {"state":"unsigned","reason":"no recorded decision shows that saving it was allowed","digest":"","decidedAt":"","decidedBy":""}
        """;

    private const string NothingEnumerated = """
        {"progress":[],"working":0,"hasOutstanding":false,"maxDepth":5,
         "recent":[],"totals":{"cycles":0,"millis":0,"fetches":0,"builds":0,
                               "evaluations":0,"probes":0,"analyzed":0,"discovered":0}}
        """;

    // One banner says the declaration is unconfirmed on every tab; on Accounts it carries Confirm.
    [Theory]
    [InlineData("discovery")]
    [InlineData("code-scanning")]
    [InlineData("data")]
    [InlineData("you")]
    [InlineData("accounts")]
    public void AnUnconfirmedDeclarationIsSaidOnceOnEveryTab(string tab)
    {
        Answer("api/owned-scope/decision", Unsigned);
        Answer("api/owned-scope", """[{"owner":"acme","kind":"organization","enabled":true}]""");

        var cut = RenderSettings(tab);

        var banner = cut.WaitForElement("[data-abom-declaration-state='unsigned']");
        Assert.Single(cut.FindAll("[data-abom-declaration-state]"));
        Assert.Equal(tab == "accounts", banner.QuerySelector("[data-abom-confirm-scope]") is not null);
    }

    private static string? Badge(IRenderedComponent<Pages.Settings> cut, string tab) =>
        cut.FindAll($"[data-abom-tab='{tab}'] [data-abom-tab-badge]").SingleOrDefault()?.TextContent.Trim();

    // A tab that needs you says so in a word on the tab, so it is found without opening each.
    [Fact]
    public void AccountsIsMarkedWhileTheDeclarationWaitsToBeConfirmed()
    {
        Answer("api/owned-scope/decision", Unsigned);

        var cut = Render<Pages.Settings>();

        cut.WaitForAssertion(() => Assert.Equal("confirm", Badge(cut, "accounts")));
        Assert.Null(Badge(cut, "discovery"));
    }

    [Fact]
    public void AccountsIsMarkedWhileAnEditIsUnsaved()
    {
        Answer("api/owned-scope/decision", """{"state":"none","reason":"","digest":"","decidedAt":"","decidedBy":""}""");
        Answer("api/owned-scope", "[]");
        Answer("api/accounts", """{"authenticated":true,"login":"octocat","accounts":[]}""");
        var cut = RenderSettings("accounts");
        cut.WaitForElement("[data-abom-new-owner] input").Change("private-org");
        cut.Find("[data-abom-declare-typed]").Click();

        cut.WaitForAssertion(() => Assert.Equal("unsaved", Badge(cut, "accounts")));
    }

    [Fact]
    public void AgentSessionsIsMarkedWhileACheckFails()
    {
        Answer("api/authoring/readiness", """
            {"known":true,"ready":false,"checks":[{"key":"copilot","name":"Copilot CLI","state":"problem","path":"","reason":"no Copilot CLI is named"}]}
            """);

        var cut = Render<Pages.Settings>();

        cut.WaitForAssertion(() => Assert.Equal("problem", Badge(cut, "agent-sessions")));
    }

    // Absence is asserted only once the page has drawn what it read, or it would hold before anything was read.
    [Fact]
    public void NoTabIsMarkedWhenNothingNeedsYou()
    {
        Answer("api/owned-scope/decision", """{"state":"signed","reason":"","digest":"ab","decidedAt":"","decidedBy":"octocat"}""");
        Answer("api/authoring/readiness", """{"known":true,"ready":true,"checks":[]}""");
        var release = Withhold("api/authoring/readiness");

        var cut = Render<Pages.Settings>();
        var drawn = cut.RenderCount;
        release();

        cut.WaitForState(() => cut.RenderCount > drawn);
        Assert.Empty(cut.FindAll("[data-abom-tab-badge]"));
    }
}
