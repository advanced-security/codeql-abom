using Abom.WebAssembly.Services;
using Abom.WebAssembly.Shared;
using Bunit;
using Microsoft.Extensions.DependencyInjection;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>
/// Somebody who wants to publish a query needs every file that makes it run, not the four a step
/// opens. What is missing is named where it would be, a run's own output is marked as not part of
/// the bundle, and the newest test says which version and which CodeQL it describes.
/// </summary>
public class QueryComponentsTests : AbomTestContext
{
    private const string Bundle = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef";

    private static string Manifest(string newestTest, bool exportable = false, string exports = "[]") => $$"""
        {"query":"acme/a","version":"v2v2v2v2v2v2v2v2","pack":"abom/custom-queries","packVersion":"2.27.0",
         "dependencies":[{"name":"codeql/actions-all","version":"0.7.0"}],"outside":["actions"],
         "development":true,"deployed":false,"bundleSha256":"{{Bundle}}",
         "components":[
           {"role":"manifest","path":"qlpack.yml","sha256":"aa","size":120,"bundled":true},
           {"role":"query","path":"src/A.ql","sha256":"bb","size":300,"bundled":true},
           {"role":"library","path":"src/lib/Helper.qll","sha256":"cc","size":40,"bundled":true},
           {"role":"qlref","path":"test/A/A.qlref","sha256":"dd","size":20,"bundled":true},
           {"role":"actual","path":"test/A/A.actual","sha256":"ee","size":10,"bundled":false}],
         "missing":[{"role":"help","path":"src/A.md","why":"no help beside the query"}],
         "newestTest":{{newestTest}},"exportable":{{(exportable ? "true" : "false")}},"exports":{{exports}}}
        """;

    private IRenderedComponent<QueryComponents> Panel(string newestTest = "null", bool exportable = false, string exports = "[]")
    {
        Answer("api/queries/components?", Manifest(newestTest, exportable, exports));
        Answer("api/queries/component?", """{"path":"src/A.ql","body":"/** @id acme/a */\nimport actions","truncated":false}""");
        var panel = Render<QueryComponents>(p => p.Add(c => c.QueryId, "acme/a"));
        panel.WaitForAssertion(() => Assert.NotEmpty(panel.FindAll("[data-abom-component]")));
        return panel;
    }

    private static void Choose(IRenderedComponent<QueryComponents> panel, string hook) =>
        panel.Find($"{hook} .abom-component-row").Click();

    // Each export's pull request says what became of it: not read from GitHub yet, or whether it merged,
    // how its tests went and the release that carries it, each linking to where GitHub shows it.
    [Fact]
    public void EachExportSaysWhatBecameOfItsPullRequest()
    {
        var panel = Panel(exports: """
            [{"version":"v2v2v2v2v2v2v2v2","bundle":"b2","repository":"acme/queries","number":9,
              "url":"https://github.com/acme/queries/pull/9","openedAt":"2026-12-03T09:00:00Z","state":"","tests":"",
              "testsUrl":"","release":"","releaseUrl":"","checkedAt":null},
             {"version":"v1v1v1v1v1v1v1v1","bundle":"b1","repository":"acme/queries","number":7,
              "url":"https://github.com/acme/queries/pull/7","openedAt":"2026-12-01T09:00:00Z","state":"merged",
              "tests":"success","testsUrl":"https://github.com/acme/queries/actions/runs/3","release":"v0.2.0",
              "releaseUrl":"https://github.com/acme/queries/releases/tag/v0.2.0","checkedAt":"2026-12-02T13:00:00Z"},
             {"version":"v0v0v0v0v0v0v0v0","bundle":"b0","repository":"acme/queries","number":5,
              "url":"https://github.com/acme/queries/pull/5","openedAt":"2026-11-30T09:00:00Z","state":"merged",
              "tests":"failure","testsUrl":"https://github.com/acme/queries/actions/runs/1","release":"",
              "releaseUrl":"","checkedAt":"2026-12-02T13:00:00Z"}]
            """);

        var rows = panel.FindAll("[data-abom-component-export-status]");
        Assert.Equal(3, rows.Count);
        Assert.Contains("#9", rows[0].TextContent);
        Assert.Contains("not read from GitHub yet", rows[0].TextContent);
        Assert.Contains("merged", rows[1].TextContent);
        Assert.Contains("tests passed", rows[1].TextContent);
        Assert.Equal("https://github.com/acme/queries/releases/tag/v0.2.0",
            rows[1].QuerySelector("[data-abom-export-release]")!.GetAttribute("href"));
        Assert.Contains("tests failed", rows[2].TextContent);
        Assert.Contains("in no release yet", rows[2].TextContent);
        Assert.Equal("https://github.com/acme/queries/pull/7", rows[1].QuerySelector("[data-abom-export-pull]")!.GetAttribute("href"));
    }

    [Fact]
    public void EveryComponentIsListedOnceUnderItsDirectoryAndWhatIsMissingIsNamedThere()
    {
        var panel = Panel();

        // Files before directories at each level, each by name, as the bundle lays them out.
        Assert.Equal(["qlpack.yml", "src/A.ql", "src/lib/Helper.qll", "test/A/A.actual", "test/A/A.qlref"],
            panel.FindAll("[data-abom-component]").Select(e => e.GetAttribute("data-abom-component")));
        Assert.Equal(["src", "src/lib", "test", "test/A"],
            panel.FindAll("[data-abom-component-directory]").Select(e => e.GetAttribute("data-abom-component-directory")));
        var missing = panel.Find("[data-abom-component-missing='src/A.md']");
        Assert.Equal("help", missing.GetAttribute("data-abom-component-role"));
        Assert.NotNull(panel.Find("[data-abom-component-directory='src'] [data-abom-component-missing='src/A.md']"));

        Choose(panel, "[data-abom-component-missing='src/A.md']");
        panel.WaitForAssertion(() =>
            Assert.Contains("no help beside the query", panel.Find("[data-abom-component-absent='src/A.md']").TextContent));
    }

    [Fact]
    public void WhatTheTestsLastWroteIsMarkedAsOutsideTheBundle()
    {
        var panel = Panel();

        Assert.Contains("not in the bundle", panel.Find("[data-abom-component='test/A/A.actual']").TextContent);
        Assert.DoesNotContain("not in the bundle", panel.Find("[data-abom-component='src/A.ql']").TextContent);
    }

    [Fact]
    public void AComponentOpensAsItIsOnDisk()
    {
        var panel = Panel();

        Choose(panel, "[data-abom-component='src/A.ql']");

        panel.WaitForAssertion(() =>
            Assert.Contains("import actions", panel.Find("[data-abom-component-view='src/A.ql']").TextContent));
        Assert.Contains(Sent, r => r.Url.Contains("api/queries/component?query=acme%2Fa&path=src%2FA.ql"));
    }

    [Fact]
    public void ComponentsThatCannotBeReadSayWhy()
    {
        Refuse("api/queries/components?", System.Net.HttpStatusCode.NotFound, "acme/a is not a query in the query directory");
        var panel = Render<QueryComponents>(p => p.Add(c => c.QueryId, "acme/a"));

        panel.WaitForAssertion(() =>
            Assert.Contains("not a query in the query directory", panel.Find("[data-abom-components-failed]").TextContent));
    }

    [Fact]
    public void TheBundleDownloadsUnderTheDigestItWasShownWith()
    {
        var panel = Panel();

        var link = panel.Find("[data-abom-component-bundle]");
        Assert.Equal("api/queries/bundle?query=acme%2Fa", link.GetAttribute("href"));
        Assert.NotNull(link.GetAttribute("download"));
        Assert.Equal(Bundle, panel.Find("[data-abom-component-digest]").GetAttribute("data-abom-component-digest"));
    }

    [Fact]
    public void ANeverTestedQuerySaysSoRatherThanShowingNoFailures()
    {
        var panel = Panel();

        Assert.Contains("never run", panel.Find("[data-abom-component-test]").TextContent);
    }

    [Fact]
    public void ATestOfAnotherVersionSaysItDoesNotDescribeTheOneOnDisk()
    {
        var panel = Panel("""{"queryId":"acme/a","queryVersion":"v1v1v1v1v1v1","cliVersion":"2.27.1","passed":true,"total":1,"failed":0,"ranAt":"2026-03-04T05:06:07Z"}""");

        var test = panel.Find("[data-abom-component-test]").TextContent;
        Assert.Contains("passed", test);
        Assert.Contains("CodeQL 2.27.1", test);
        Assert.Contains("an earlier version", test);
    }

    [Fact]
    public void WithNoHomeAppTheExportIsOfferedDisabledSayingWhy()
    {
        var panel = Panel();

        Assert.Empty(panel.FindAll("[data-abom-component-export]"));
        var blocked = panel.Find("[data-abom-component-export-blocked]");
        Assert.True(blocked.HasAttribute("disabled"));
        Assert.Contains("app create --home", blocked.Closest("[data-abom-tip]")!.GetAttribute("data-abom-tip"));
    }

    [Fact]
    public void AnExportOpensAPullRequestAndBecomesItsLink()
    {
        AnswerWrite("api/queries/export", """
            {"url":"https://github.com/acme/queries/pull/7","target":"acme/queries","decision":"sha256:dd","bundle":"b"}
            """);
        var panel = Panel(exportable: true);

        panel.Find("[data-abom-component-export]").Click();

        panel.WaitForAssertion(() =>
        {
            var link = panel.Find("[data-abom-component-exported]");
            Assert.Equal("https://github.com/acme/queries/pull/7", link.GetAttribute("href"));
            Assert.Contains("acme/queries", link.TextContent);
        });
        // A second press would open the same pull request again; the link replaces the button.
        Assert.Empty(panel.FindAll("[data-abom-component-export]"));
        // The bundle sent is the one shown, so the server exports only what was reviewed.
        Assert.Contains(Sent, r => r.Method == "POST" && r.Url.Contains("api/queries/export?query=acme%2Fa&bundle=" + Bundle));
    }

    // The pull request's address is the server's answer, followed only over http(s).
    [Fact]
    public void AnExportedPullRequestLinkIsNeverAScript()
    {
        AnswerWrite("api/queries/export", """
            {"url":"javascript:alert(1)","target":"acme/queries","decision":"sha256:dd","bundle":"b"}
            """);
        var panel = Panel(exportable: true);

        panel.Find("[data-abom-component-export]").Click();

        panel.WaitForAssertion(() => Assert.NotEmpty(panel.FindAll("[data-abom-component-export-done]")));
        Assert.All(panel.FindAll("[href]"), a => Assert.DoesNotContain("javascript:", a.GetAttribute("href")));
    }

    [Fact]
    public void ARefusedExportSaysWhyAndOpensNothing()
    {
        RefuseWrite("api/queries/export", System.Net.HttpStatusCode.Conflict,
            "the home App is installed on every repository of acme; choose only the home repository");
        var panel = Panel(exportable: true);

        panel.Find("[data-abom-component-export]").Click();

        panel.WaitForAssertion(() =>
            Assert.Contains("every repository of acme", panel.Find("[data-abom-component-export-refused]").TextContent));
        Assert.Empty(panel.FindAll("[data-abom-component-exported]"));
    }

    // Demo never helps share practice data: the server refuses the bundle, and the dialog does not
    // offer a download that can only fail.
    [Fact]
    public async Task ADemoOffersNoBundleDownload()
    {
        Answer("api/instance", """{"mode":"demo","dataset":"demo-abc","scenario":"corpus-1","repositories":"simulated"}""");
        await Services.GetRequiredService<InstanceService>().LoadAsync();
        var panel = Panel();

        Assert.Contains("Demo", panel.Find("[data-abom-demo-withheld]").TextContent);
        Assert.Empty(panel.FindAll("[data-abom-component-bundle]"));
    }

    [Fact]
    public void AnOrdinaryInstanceOffersTheBundle()
    {
        var panel = Panel();

        Assert.NotEmpty(panel.FindAll("[data-abom-component-bundle]"));
        Assert.Empty(panel.FindAll("[data-abom-demo-withheld]"));
    }

    // An export's pull request is listed with what became of it as soon as it opens, beside the file the
    // reader has open; only the exports are read again, so the bundle stays the one the reader reviewed.
    [Fact]
    public void AnExportIsFollowedWithoutReopeningAndTheReviewedBundleStays()
    {
        AnswerWrite("api/queries/export", """
            {"url":"https://github.com/acme/queries/pull/7","target":"acme/queries","decision":"sha256:dd","bundle":"b"}
            """);
        var panel = Panel(exportable: true);
        Choose(panel, "[data-abom-component='src/A.ql']");
        panel.WaitForAssertion(() => Assert.NotEmpty(panel.FindAll("[data-abom-component-view='src/A.ql']")));
        Assert.Empty(panel.FindAll("[data-abom-component-export-status]"));

        Answer("api/queries/exports?", """
            {"exports":[{"version":"v2v2v2v2v2v2v2v2","bundle":"b2","repository":"acme/queries","number":7,
              "url":"https://github.com/acme/queries/pull/7","openedAt":"2026-12-03T09:00:00Z","state":"","tests":"",
              "testsUrl":"","release":"","releaseUrl":"","checkedAt":null}]}
            """);
        panel.Find("[data-abom-component-export]").Click();

        panel.WaitForAssertion(() => Assert.Contains("#7", panel.Find("[data-abom-component-export-status]").TextContent));
        Assert.NotEmpty(panel.FindAll("[data-abom-component-view='src/A.ql']"));
        Assert.Equal(Bundle, panel.Find("[data-abom-component-digest]").GetAttribute("data-abom-component-digest"));
        // Only the exports are read again: the components, which ask GitHub and hash the bundle, are not.
        Assert.Single(Sent, r => r.Url.Contains("api/queries/components?"));
        Assert.Contains(Sent, r => r.Url.Contains("api/queries/exports?query=acme%2Fa"));
    }

    // What became of each export changes on GitHub while the dialog is open, so it is read again on the
    // reader's beat, as every open view is.
    [Fact]
    public void TheExportsAreReadAgainOnTheReadersBeat()
    {
        var panel = Panel(exportable: true);

        Assert.Equal(TimeSpan.FromSeconds(FollowService.DefaultSeconds), panel.Instance.Beat);
    }

    // A dialog closed while its components are still being read never starts following: nothing would be
    // left to stop it, and the closed dialog would ask again on every beat.
    [Fact]
    public async Task ADialogClosedWhileItsComponentsAreReadNeverStartsFollowing()
    {
        Answer("api/queries/components?", Manifest("null", exportable: true));
        var release = Withhold("api/queries/components?");
        var panel = Render<QueryComponents>(p => p.Add(c => c.QueryId, "acme/a"));
        var dialog = panel.Instance;

        await DisposeComponentsAsync();
        release();

        Assert.False(SpinWait.SpinUntil(() => dialog.Beat != TimeSpan.Zero, TimeSpan.FromSeconds(1)),
            "a closed dialog started following once its components arrived");
    }
}
