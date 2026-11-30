using Bunit;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>
/// The crawl controls have to say which of the two acts each one performs.
///
/// <para>Enumeration lists the repositories under a declared account. Analysis builds a database
/// for each one and runs the suites. They cost wildly different things — seconds against minutes
/// per repository — and shipped, one button said "Start" and the other act had no presence at all,
/// so a first-run operator could not tell that anything had happened before they pressed it.</para>
/// </summary>
public sealed class DiscoveryActTests : AbomTestContext
{
    private void Serve(DiscoveryStateBuilder state, string ownedScope)
    {
        Answer("api/discovery/status", state.ToJson());
        Answer("api/frontier", "[]");
        Answer("api/owned-scope", ownedScope);
    }

    /// "Start" alone names no act. What it spends is minutes per repository, so it says so.
    [Fact]
    public void TheRunControlNamesAnalysisRatherThanSayingOnlyStart()
    {
        Serve(DiscoveryStateBuilder.NeverStarted().WithOwned(198, 0), "[{\"owner\":\"octo-org\"}]");

        var cut = Render<Shared.DiscoveryControls>();

        var run = cut.Find("[data-abom-run]");
        Assert.Contains("analysis", run.TextContent, StringComparison.OrdinalIgnoreCase);
    }

    /// With nothing declared there is nothing to analyze, and offering analysis as the next step
    /// sends the operator to a control that cannot help them.
    [Fact]
    public void NothingDeclaredSendsTheOperatorToSettingsRatherThanOfferingAnalysis()
    {
        Serve(DiscoveryStateBuilder.NeverStarted(), "[]");

        var cut = Render<Shared.DiscoveryControls>();

        cut.WaitForAssertion(() =>
        {
            var act = cut.Find("[data-abom-enumeration]");
            Assert.Contains("Settings", act.TextContent);
        });
    }

    /// Enumeration's result is the owned tier, which is how it is observable at all — nothing
    /// records enumeration as an event. Reporting it apart from analysis is what makes the two
    /// acts distinguishable.
    [Fact]
    public void WhatEnumerationProducedIsStatedApartFromWhatAnalysisDid()
    {
        Serve(DiscoveryStateBuilder.NeverStarted().WithOwned(198, 12),
              "[{\"owner\":\"octo-org\"}]");

        var cut = Render<Shared.DiscoveryControls>();

        cut.WaitForAssertion(() =>
        {
            var act = cut.Find("[data-abom-enumeration]");
            Assert.Contains("198", act.TextContent);
            Assert.DoesNotContain("Settings", act.TextContent);
        });
    }

    /// A declaration that has produced no repositories yet is a different state from one that
    /// produced some, and saying "0 repositories" as though that were a finding would be wrong.
    [Fact]
    public void ADeclarationThatHasEnumeratedNothingSaysSoRatherThanReportingZero()
    {
        Serve(DiscoveryStateBuilder.NeverStarted().WithOwned(0, 0), "[{\"owner\":\"octo-org\"}]");

        var cut = Render<Shared.DiscoveryControls>();

        cut.WaitForAssertion(() =>
        {
            var act = cut.Find("[data-abom-enumeration]");
            Assert.Contains("octo-org", act.TextContent);
            Assert.DoesNotContain("0 repositories", act.TextContent);
        });
    }

    /// Nothing retries unavailable work on its own, so the one control that does has to say how
    /// much it applies to before it is pressed, like the tier buttons beside it.
    [Fact]
    public void RetryingUnavailableWorkStatesHowMuchBeforeItIsPressed()
    {
        Serve(DiscoveryStateBuilder.Drained(), "[]");

        var cut = Render<Shared.DiscoveryControls>();

        cut.WaitForAssertion(() =>
        {
            var retry = cut.Find("[data-abom-retry-unavailable]");
            Assert.Contains("unavailable (40)", retry.TextContent);
            Assert.False(retry.HasAttribute("disabled"));
        });
    }

    /// A reference assembled from an expression stays unavailable whatever access changes, and a
    /// note that counted only what went back would leave those looking like a retry that failed.
    [Fact]
    public void RetryingSaysWhatItPutBackAndWhatItCouldNot()
    {
        Serve(DiscoveryStateBuilder.Drained(), "[]");
        Answer("api/discovery/retry-unavailable",
            $$"""{"requeued":37,"namesNoRepository":3,"state":{{DiscoveryStateBuilder.Drained().ToJson()}}}""");

        var cut = Render<Shared.DiscoveryControls>();
        cut.WaitForAssertion(() => cut.Find("[data-abom-retry-unavailable]"));
        cut.Find("[data-abom-retry-unavailable]").Click();

        cut.WaitForAssertion(() =>
        {
            Assert.Contains(Sent, r => r.Method == "POST"
                && r.Url.Contains("api/discovery/retry-unavailable", StringComparison.Ordinal));
            Assert.Contains("37 put back", cut.Markup);
            Assert.Contains("3 naming no repository", cut.Markup);
        });
    }

    [Fact]
    public void NothingUnavailableLeavesNothingToRetry()
    {
        Serve(DiscoveryStateBuilder.NeverStarted(), "[]");

        var cut = Render<Shared.DiscoveryControls>();

        cut.WaitForAssertion(() =>
            Assert.True(cut.Find("[data-abom-retry-unavailable]").HasAttribute("disabled")));
    }

    private const string UnsignedDecision = """
        {"state":"unsigned","reason":"no recorded decision shows that saving it was allowed","digest":"","decidedAt":"","decidedBy":""}
        """;

    // The crawl has nothing outstanding because nothing is yours yet, not because nothing was found.
    [Fact]
    public void TheCrawlSaysItWaitsOnTheDeclarationRatherThanThatNothingWasEnumerated()
    {
        Answer("api/owned-scope/decision", UnsignedDecision);
        Answer("api/discovery/objective", """
            {"progress":[],"working":0,"hasOutstanding":false,"maxDepth":5,
             "recent":[],"totals":{"cycles":0,"millis":0,"fetches":0,"builds":0,
                                   "evaluations":0,"probes":0,"analyzed":0,"discovered":0}}
            """);
        Serve(DiscoveryStateBuilder.NeverStarted(), """[{"owner":"has-ghas","kind":"organization","enabled":true}]""");

        var cut = Render<Shared.DiscoveryControls>();

        cut.WaitForAssertion(() => Assert.Contains("not confirmed", cut.Find("[data-abom-objective-empty]").TextContent));
        Assert.DoesNotContain("Nothing has been enumerated yet", cut.Markup);
        cut.WaitForAssertion(() => Assert.Contains("not confirmed", cut.Find("[data-abom-enumeration]").TextContent));
        Assert.DoesNotContain("enumerated under it", cut.Find("[data-abom-enumeration]").TextContent);
    }

    // Re-analyzing what you own has nothing to act on until the declaration is confirmed, so the
    // button says so and is refused with the reason, rather than offering to re-analyze none.
    [Fact]
    public void ReanalyzingWhatYouOwnWaitsOnTheDeclaration()
    {
        Answer("api/owned-scope/decision", UnsignedDecision);
        Answer("api/discovery/suites", """
            {"available":[],"verified":true,"tiers":{"owned":[],"direct":[],"transitive":[]},"counts":{}}
            """);
        Serve(DiscoveryStateBuilder.Drained(), """[{"owner":"has-ghas","kind":"organization","enabled":true}]""");

        var cut = Render<Shared.DiscoveryControls>();

        cut.WaitForAssertion(() =>
        {
            var owned = cut.FindAll(".abom-requeue-tier").Single(b => b.TextContent.Trim().StartsWith("owned"));
            Assert.Equal("owned (not confirmed)", owned.TextContent.Trim());
            Assert.True(owned.HasAttribute("disabled"));
            Assert.Contains("not confirmed", owned.Closest("[data-abom-tip]")!.GetAttribute("data-abom-tip"));
        });
        Assert.DoesNotContain("owned (0)", cut.Markup);
    }
}
