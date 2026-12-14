using Bunit;
using Microsoft.Extensions.DependencyInjection;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>A control your role does not allow is offered disabled, its tip naming the role it needs, rather than refused on press.</summary>
public sealed class RoleRefusalTests : AbomTestContext
{
    private static void SaysTheRoleItNeeds(AngleSharp.Dom.IElement control)
    {
        Assert.True(control.HasAttribute("disabled"));
        Assert.Contains("needs the operator role", control.Closest("[data-abom-tip]")!.GetAttribute("data-abom-tip"));
    }

    [Fact]
    public void AnExportTheRoleDoesNotAllowIsDisabledNamingTheRole()
    {
        SignedInAs("viewer");
        Answer("api/queries/components?", """
            {"query":"acme/a","version":"v2","pack":"abom/custom-queries","packVersion":"2.27.0","dependencies":[],
             "outside":[],"development":true,"deployed":false,"bundleSha256":"ab","missing":[],"newestTest":null,
             "components":[{"role":"query","path":"src/A.ql","sha256":"bb","size":3,"bundled":true}],
             "exportable":true,"exportTarget":"acme/queries","exportBlocked":""}
            """);

        var panel = Render<Shared.QueryComponents>(p => p.Add(c => c.QueryId, "acme/a"));

        panel.WaitForAssertion(() => SaysTheRoleItNeeds(panel.Find("[data-abom-component-export-blocked]")));
    }

    [Fact]
    public void APruneTheRoleDoesNotAllowIsDisabledNamingTheRole()
    {
        SignedInAs("viewer");
        Answer("api/owned-scope", """[{"owner":"octo-org","kind":"organization","enabled":true}]""");
        Answer("api/prune", """
            {"declared":2,"reachable":10,"removed":{"repositories":3,"nodes":40,"edges":12,"queued":0},
             "tombstoned":5,"applied":false,"unavailable":"","live":{"nodes":400,"edges":300},
             "majority":false,"proof":"P1","checkouts":[]}
            """);

        var control = Render<Shared.PruneControl>();

        control.WaitForAssertion(() =>
        {
            SaysTheRoleItNeeds(control.Find("[data-abom-prune-review]"));
            SaysTheRoleItNeeds(control.Find("[data-abom-prune-compact]"));
        });
    }

    [Fact]
    public void ADeclarationTheRoleMayNotDecideIsDisabledNamingTheRole()
    {
        SignedInAs("viewer");
        Answer("api/owned-scope/decision", """{"state":"unsigned","reason":"it names no decision","digest":"","decidedAt":"","decidedBy":""}""");
        Answer("api/owned-scope", """[{"owner":"acme","kind":"organization","enabled":true,"includesOnly":false,"includes":[],"declaredAt":"","declaredBy":"cli","state":"confirmed"}]""");
        Answer("api/owner-candidates", "[]");
        Answer("api/accounts", """{"authenticated":true,"login":"grace","host":"github.com","verifiedAt":"","problem":null,"canReadMemberships":true,"accounts":[]}""");

        var cut = Render<Shared.SettingsAccounts>();

        cut.WaitForAssertion(() =>
        {
            SaysTheRoleItNeeds(cut.Find("[data-abom-confirm-scope]"));
            SaysTheRoleItNeeds(cut.Find("[data-abom-save]"));
        });
    }

    // Both ask GitHub through the server, which decides them as steering discovery.
    [Fact]
    public void ChoosingRepositoriesAndAddingAPropertyScopeNameTheRoleTheyNeed()
    {
        // May do everything else, so a control gated on the wrong operation is offered.
        SignedInAs("operator", "abom/declare-scope", "abom/verify-identity", "abom/saved-view", "abom/configure");
        Answer("api/owned-scope/decision", """{"state":"signed","reason":""}""");
        Answer("api/owned-scope", """[{"owner":"acme","kind":"organization","enabled":true,"includesOnly":true,"includes":["app"],"declaredBy":"cli","state":"confirmed"}]""");
        Answer("api/owner-candidates", "[]");
        Answer("api/accounts", """{"authenticated":true,"login":"grace","host":"github.com","verifiedAt":"","problem":null,"canReadMemberships":true,"accounts":[]}""");

        var cut = Render<Shared.SettingsAccounts>();

        cut.WaitForAssertion(() =>
        {
            SaysTheRoleItNeeds(cut.Find("[data-abom-choose-repos='acme']"));
            SaysTheRoleItNeeds(cut.Find("[data-abom-add-scope='acme']"));
        });
    }

    // The control is refused as soon as the role is read, not offered until the panel's other reads return.
    [Fact]
    public void AnalysisIsRefusedBeforeTheRestOfTheControlsLoad()
    {
        SignedInAs("viewer");
        Answer("api/discovery/status", DiscoveryStateBuilder.NeverStarted().WithOwned(198, 0).ToJson());
        Answer("api/frontier", "[]");
        Answer("api/owned-scope", """[{"owner":"octo-org"}]""");
        var me = Withhold("api/me");
        var release = Withhold("api/discovery/status");
        var cut = Render<Shared.DiscoveryControls>();

        me();

        cut.WaitForAssertion(() => SaysTheRoleItNeeds(cut.Find("[data-abom-run]")));
        release();
    }

    // Every control on the panel is one operation, so a role that may not start analysis may use none of them.
    [Fact]
    public void EveryDiscoveryControlTheRoleMayNotUseIsDisabledNamingTheRole()
    {
        SignedInAs("viewer");
        Answer("api/discovery/status", DiscoveryStateBuilder.NeverStarted().WithOwned(198, 0).ToJson());
        Answer("api/frontier", "[]");
        Answer("api/owned-scope", """[{"owner":"octo-org"}]""");

        var cut = Render<Shared.DiscoveryControls>();

        cut.WaitForAssertion(() =>
        {
            var controls = cut.FindAll("button.abom-requeue");
            Assert.NotEmpty(controls);
            foreach (var control in controls)
            {
                SaysTheRoleItNeeds(control);
            }
            SaysTheRoleItNeeds(cut.Find("[data-abom-resume-on-start] input"));
        });
    }

    // A refusal the page did not foresee still says why, rather than ending the page.
    [Fact]
    public void AReanalysisTheServerRefusesSaysWhy()
    {
        Answer("api/discovery/status", DiscoveryStateBuilder.NeverStarted().WithOwned(198, 0).ToJson());
        Answer("api/frontier", "[]");
        Answer("api/owned-scope", """[{"owner":"octo-org"}]""");
        foreach (var tier in new[] { "owned", "direct", "transitive" })
        {
            RefuseWrite("api/discovery/requeue/" + tier, System.Net.HttpStatusCode.Forbidden,
                "re-analyzing needs the operator role");
        }

        var cut = Render<Shared.DiscoveryControls>();
        cut.WaitForAssertion(() => Assert.NotEmpty(cut.FindAll(".abom-requeue-tier")));
        cut.FindAll(".abom-requeue-tier")[0].Click();

        cut.WaitForAssertion(() => Assert.Contains("re-analyzing needs the operator role", cut.Markup));
    }

    // The control is given the refusal to disable itself by, and the tip says what it needs.
    [Fact]
    public void AGuardedControlIsGivenTheRefusalAndItsTipSaysWhatIsNeeded()
    {
        SignedInAs("operator", "abom/discovery-control");

        var refused = Render<Shared.Guarded>(p => p
            .Add(g => g.Operation, "abom/configure").Add(g => g.Tip, "Save this pool's rate.")
            .Add(g => g.ChildContent, (string? refusal) => b => b.AddMarkupContent(0, $"<button disabled=\"{refusal is not null}\">Save</button>")));
        refused.WaitForAssertion(() => Assert.Contains("needs the admin role",
            refused.Find("[data-abom-tip]").GetAttribute("data-abom-tip")));

        // Drawn once the role is read, so what it offers is the role's answer and not the unread default.
        var allowed = Render<Shared.Guarded>(p => p
            .Add(g => g.Operation, "abom/discovery-control").Add(g => g.Tip, "Start the crawl.")
            .Add(g => g.ChildContent, (string? refusal) => b => b.AddMarkupContent(0, $"<button data-refused=\"{refusal is not null}\">Start</button>")));
        Assert.Equal("Start the crawl.", allowed.Find("[data-abom-tip]").GetAttribute("data-abom-tip"));
        Assert.Equal("False", allowed.Find("button").GetAttribute("data-refused"));
    }

    // The bar's start button is on every page, so it is the first a viewer would press.
    [Fact]
    public void TheBarDoesNotOfferAViewerToStartTheCrawl()
    {
        SignedInAs("viewer");
        Answer("api/discovery/status", DiscoveryStateBuilder.NeverStarted().ToJson());

        var bar = Render<Shared.CrawlStatus>();

        bar.WaitForAssertion(() => SaysTheRoleItNeeds(bar.Find("[data-abom-crawl-toggle]")));
    }

    // The operation each control is decided as, as the server's route table has it.
    private static readonly Dictionary<string, string> Operations = new()
    {
        ["RefreshAccountsAsync"] = "abom/verify-identity",
        ["ListAccountRepositoriesAsync"] = "abom/discovery-control",
        ["ReadAccountPropertiesAsync"] = "abom/discovery-control",
        ["SetDiscoveryAsync"] = "abom/discovery-control",
        ["SetResumeOnStartAsync"] = "abom/discovery-control",
        ["RequeueTierAsync"] = "abom/discovery-control",
        ["RequeueStaleAsync"] = "abom/discovery-control",
        ["RequeueRepositoryAsync"] = "abom/discovery-control",
        ["ResyncAsync"] = "abom/discovery-control",
        ["RetryUnavailableAsync"] = "abom/discovery-control",
        ["SetOwnedScopeAsync"] = "abom/declare-scope",
        ["VerifyLockAsync"] = "abom/lock-verify",
        ["SendCodeScanningAsync"] = "abom/enable-code-scanning",
        ["SetPoolRateAsync"] = "abom/configure",
        ["SetTierSuitesAsync"] = "abom/configure",
        ["SetToolPathAsync"] = "abom/configure",
        ["TestQueryAsync"] = "abom/query-test",
        ["PrintQueryAstAsync"] = "abom/query-test",
        ["AdvanceQueryStageAsync"] = "abom/query-lifecycle",
        ["ExportQueryAsync"] = "abom/export-query",
        ["SaveQueryRequestAsync"] = "abom/query-request",
        ["DeleteQueryRequestAsync"] = "abom/query-request",
        ["ReadRequestExampleAsync"] = "abom/query-request",
        ["StartAuthoringSessionAsync"] = "abom/authoring",
        ["StopAuthoringSessionAsync"] = "abom/authoring",
        ["StartDraftAsync"] = "abom/authoring",
        ["StopDraftAsync"] = "abom/authoring",
        ["StartAnalysisRunAsync"] = "abom/requested-run",
        ["ExecuteAnalysisRunAsync"] = "abom/requested-run",
        ["CancelAnalysisRunAsync"] = "abom/requested-run",
        ["ConvertHeldAsync"] = "abom/requested-run",
        ["StartComparisonAsync"] = "abom/requested-run",
        ["ApplyPruneAsync"] = "abom/prune",
        ["CompactPruneAsync"] = "abom/prune",
        ["SaveViewAsync"] = "abom/saved-view",
        ["ForgetViewAsync"] = "abom/saved-view",
    };

    // Sent only straight after the control named here, which is the act a role is offered.
    private static readonly Dictionary<string, string> Follows = new() { ["EnumerateOwnedScopeAsync"] = "SetOwnedScopeAsync" };

    // Writes the server decides nothing about: ending or keeping your own session, and asking what a
    // declaration would change.
    private static readonly string[] Ungoverned = ["SignOutAsync", "KeepSessionAsync", "PreviewOwnedScopeAsync"];

    // Every call that changes something is in the table above, so a control added later is not left out.
    [Fact]
    public async Task EveryControlIsDecidedAsAnOperation()
    {
        var api = Services.GetRequiredService<Services.AbomApi>();
        var writes = new List<string>();
        foreach (var method in ApiCalls.All)
        {
            var before = Sent.Count;
            await ApiCalls.Call(api, method);
            if (Sent.Count > before && Sent[^1].Method != "GET") writes.Add(method.Name);
        }

        Assert.Equal(Operations.Keys.Concat(Follows.Keys).Concat(Ungoverned).Order(), writes.Order());
    }

    // Each control call site is gated in its file, a child it draws, or every host; never from a service, where no gate sees it.
    [Fact]
    public void EveryControlThatChangesSomethingSaysWhichRoleItNeeds()
    {
        var root = Path.GetFullPath(Path.Join(AppContext.BaseDirectory, "../../../../.."));
        var razor = Directory.EnumerateFiles(Path.Join(root, "Shared"), "*.razor")
            .Concat(Directory.EnumerateFiles(Path.Join(root, "Pages"), "*.razor"))
            .ToDictionary(f => Path.GetFileNameWithoutExtension(f), File.ReadAllText);
        var call = new System.Text.RegularExpressions.Regex(@"\b[Aa]pi\.(\w+)(?:<[^>()]*>)?\(");

        bool Draws(string host, string component) =>
            System.Text.RegularExpressions.Regex.IsMatch(razor[host], $@"<{component}[\s/>]");

        bool Guards(string file, string operation) => razor[file].Contains($"Operation=\"{operation}\"", StringComparison.Ordinal);

        bool Hosted(string file, string operation, int depth)
        {
            var hosts = razor.Keys.Where(host => host != file && Draws(host, file)).ToList();
            return depth < 4 && hosts.Count > 0 && hosts.All(host => Guards(host, operation) || Hosted(host, operation, depth + 1));
        }

        bool Gated(string file, string operation) =>
            Guards(file, operation)
            || razor.Keys.Any(child => child != file && Draws(file, child) && Guards(child, operation))
            || Hosted(file, operation, 0);

        var ungated = new List<string>();
        foreach (var (file, text) in razor)
        {
            var called = call.Matches(text).Select(m => m.Groups[1].Value).ToHashSet();
            foreach (var method in called)
            {
                if (Operations.TryGetValue(method, out var operation) && !Gated(file, operation))
                    ungated.Add($"{file}: {method} needs {operation}");
                if (Follows.TryGetValue(method, out var first) && !called.Contains(first))
                    ungated.Add($"{file}: {method} without {first}");
            }
        }
        foreach (var service in Directory.EnumerateFiles(Path.Join(root, "Services"), "*.cs")
                     .Where(f => !f.EndsWith("AbomApi.cs", StringComparison.Ordinal)))
        {
            ungated.AddRange(call.Matches(File.ReadAllText(service)).Select(m => m.Groups[1].Value)
                .Where(m => Operations.ContainsKey(m) || Follows.ContainsKey(m))
                .Select(m => $"{Path.GetFileName(service)}: {m} is called where no control can be gated"));
        }

        Assert.Empty(ungated);
    }
}
