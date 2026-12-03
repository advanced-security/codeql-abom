using Abom.WebAssembly.Services;
using Bunit;
using Microsoft.Extensions.DependencyInjection;
using Xunit;

namespace Abom.WebAssembly.Tests;

public class TutorialFlowTests : AbomTestContext
{
    [Fact]
    public void TheOverviewFollowsTheWorkInsteadOfTouringTheGraph()
    {
        var overview = TutorialLessons.All.Single(l => l.Id == "orientation");
        Assert.Equal(new[]
        {
            "/settings?tab=accounts", "/inventory?unit=coverage",
            "/codeql?tab=requests", "/codeql?tab=catalog", "/codeql?tab=runs", "/codeql?tab=suites",
            "/inventory", "/inventory?unit=dependencies", "$node", "/inventory?unit=workflows",
        }, overview.Steps.Select(s => s.Route));
        Assert.DoesNotContain(overview.Steps, step => step.Route.Contains("explor", StringComparison.Ordinal));
    }

    [Fact]
    public void LessonsUsePlainLanguageAndNoTutorialOnlyPickers()
    {
        var copy = string.Join(" ", TutorialLessons.All.SelectMany(l => l.Steps)
            .Select(s => $"{s.Title} {s.Text} {s.Detail}"));
        Assert.DoesNotContain("seed", copy, StringComparison.OrdinalIgnoreCase);
        Assert.DoesNotContain("upstream provenance", copy, StringComparison.OrdinalIgnoreCase);
        Assert.DoesNotContain(TutorialLessons.All.SelectMany(l => l.Steps),
            s => s.Preview.EndsWith("-picker", StringComparison.Ordinal));
    }

    [Fact]
    public async Task ProgressUsesTheCompleteFixedStepListAndOffersRelatedLessonsAtTheEnd()
    {
        var service = Services.GetRequiredService<TutorialService>();
        await service.InitializeAsync();
        await service.StartAsync("orientation");
        var cut = Render<Shared.TutorialHost>();
        var total = service.Active!.Steps.Count;
        for (var step = 0; step < total; step++)
        {
            cut.WaitForAssertion(() =>
            {
                var progress = cut.Find("[data-abom-tutorial-progress]");
                Assert.Equal(total.ToString(), progress.GetAttribute("aria-valuemax"));
                Assert.Equal(step.ToString(), progress.GetAttribute("aria-valuenow"));
                Assert.DoesNotContain("Read explanation instead", cut.Markup);
                Assert.Empty(cut.FindAll("[data-abom-tutorial-search], [data-abom-tutorial-choice]"));
            });
            if (step + 1 < total) await cut.InvokeAsync(service.Next);
        }
        Assert.NotEmpty(cut.FindAll("[data-abom-tutorial-related]"));
    }

    [Fact]
    public void DashboardScopesHaveTheirOwnHeadingAfterTutorials()
    {
        Answer("api/summary", "{}");
        var cut = Render<Pages.Home>();
        Assert.Equal("Explore your inventory", cut.Find("[data-abom-home-scopes] h2").TextContent.Trim());
        Assert.True(cut.Markup.IndexOf("data-abom-tutorial-checklist", StringComparison.Ordinal)
            < cut.Markup.IndexOf("data-abom-home-scopes", StringComparison.Ordinal));
    }

    [Fact]
    public void FindingDetailsLinkToRecordedAssetsWithoutGuessingMissingOnes()
    {
        var cut = Render<Shared.FindingReviewDetail>(p => p.Add(c => c.Details, new Models.FindingDetails
        {
            Assets = [new() { Key = "acme/action", Kind = "action" }],
        }));
        Assert.Equal("/node/acme%2Faction", cut.Find("[data-abom-finding-asset]").GetAttribute("href"));
        cut.Render(p => p.Add(c => c.Details, new Models.FindingDetails()));
        Assert.Empty(cut.FindAll("[data-abom-finding-asset]"));
    }

    [Fact]
    public async Task RelatedTutorialsCompleteOnlyTheFinishedLessonWithoutAnExtraStep()
    {
        var service = Services.GetRequiredService<TutorialService>();
        await service.InitializeAsync();
        await service.StartAsync("orientation");
        while (!service.LastStep) service.Next();
        await service.FinishAndStartAsync("lifecycle");

        Assert.True(service.Completed(TutorialLessons.All.Single(l => l.Id == "orientation")));
        Assert.False(service.Completed(TutorialLessons.All.Single(l => l.Id == "lifecycle")));
        Assert.Equal("lifecycle", service.Active!.Id);
        Assert.Equal(0, service.StepIndex);
    }

    [Fact]
    public void InternalOriginValuesAreNotUsedAsFilterLabels()
    {
        Answer("api/filters", """[{"name":"origins","label":"Origin","arity":"list","values":["seed"],"surfaces":["inventory"]}]""");
        Services.GetRequiredService<ScopeService>().Set(new ViewSpec { Origins = ["seed"] });
        var cut = Render<Shared.FilterPicker>(p => p.Add(c => c.Surface, "inventory"));
        cut.WaitForAssertion(() =>
        {
            var chip = cut.Find("[data-abom-filter-chip='origins']");
            Assert.DoesNotContain("seed", chip.TextContent);
            Assert.DoesNotContain("seed", chip.GetAttribute("title"));
        });
    }
}

public class TutorialServedSubjectsTests : AbomTestContext
{
    private async Task<(TutorialService Tutorial, IRenderedComponent<Shared.TutorialHost> Host)> StartAt(string lesson, string step)
    {
        var tutorial = Services.GetRequiredService<TutorialService>();
        await tutorial.InitializeAsync();
        await tutorial.StartAsync(lesson);
        var host = Render<Shared.TutorialHost>();
        while (tutorial.Step!.Id != step) await host.InvokeAsync(tutorial.Next);
        return (tutorial, host);
    }

    private string Address => Services.GetRequiredService<Microsoft.AspNetCore.Components.NavigationManager>().Uri;

    // A lesson about sessions opens one the server holds, ended, rather than describing one.
    [Fact]
    public async Task ALessonOpensARequestASessionWorkedRatherThanAPreview()
    {
        Answer("api/query-requests", """{"requests":[{"rowId":2,"title":"Unworked"},{"rowId":5,"title":"Worked"}]}""");
        Answer("api/query-requests/2/sessions", """{"sessions":[]}""");
        Answer("api/query-requests/5/sessions", """{"sessions":[{"rowId":9,"state":"finished","endedAt":"2026-01-02T00:00:00Z"}]}""");
        var (_, host) = await StartAt("lifecycle", "session");

        host.WaitForAssertion(() =>
        {
            Assert.EndsWith("/codeql?tab=requests&request=5", Address);
            Assert.Empty(host.FindAll("[data-abom-tutorial-preview]"));
        });
    }

    // A session stopped while it waited has an end but did no work, so it records no failing or passing test.
    [Fact]
    public async Task ASessionStoppedBeforeItsWorkIsNotAWorkedExample()
    {
        Answer("api/query-requests", """{"requests":[{"rowId":2,"title":"Stopped"},{"rowId":5,"title":"Worked"}]}""");
        Answer("api/query-requests/2/sessions", """{"sessions":[{"rowId":3,"state":"stopped","endedAt":"2026-01-02T00:00:00Z"}]}""");
        Answer("api/query-requests/5/sessions", """{"sessions":[{"rowId":9,"state":"finished","startedAt":"2026-01-01T00:00:00Z","endedAt":"2026-01-02T00:00:00Z"}]}""");
        var (_, host) = await StartAt("new-rule", "tests");

        host.WaitForAssertion(() => Assert.EndsWith("/codeql?tab=requests&request=5", Address));
    }

    // A lookup still in flight is not "none", and one a newer step superseded must not decide that step.
    [Fact]
    public async Task SteppingAwayAndBackDuringTheLookupStillOpensTheWorkedRequest()
    {
        var release = Withhold("api/query-requests");
        Answer("api/query-requests", """{"requests":[{"rowId":5,"title":"Worked"}]}""");
        Answer("api/query-requests/5/sessions", """{"sessions":[{"rowId":9,"state":"finished","endedAt":"2026-01-02T00:00:00Z"}]}""");
        var (tutorial, host) = await StartAt("lifecycle", "requests");

        await host.InvokeAsync(tutorial.Next);
        await host.InvokeAsync(tutorial.Back);
        await host.InvokeAsync(tutorial.Next);
        release();

        host.WaitForAssertion(() =>
        {
            Assert.Equal("session", tutorial.Step!.Id);
            Assert.EndsWith("/codeql?tab=requests&request=5", Address);
            Assert.Empty(host.FindAll("[data-abom-tutorial-preview]"));
        });
        // The target is handed over after the render that removed the preview, which no render follows.
        host.Render();
        Assert.Equal("[data-abom-request-open='5'] [data-abom-session]",
            JSInterop.Invocations["abomTutorial.show"][^1].Arguments[0]);
    }

    // The session's tabs are its evidence; the reader opens them in place, while its other controls stay closed.
    [Fact]
    public async Task TheSessionStepLetsTheReaderOpenTheSessionsTabs()
    {
        Answer("api/query-requests", """{"requests":[{"rowId":5,"title":"Worked"}]}""");
        Answer("api/query-requests/5/sessions", """{"sessions":[{"rowId":9,"state":"finished","endedAt":"2026-01-02T00:00:00Z"}]}""");
        var (_, host) = await StartAt("lifecycle", "session");

        host.WaitForAssertion(() => Assert.EndsWith("&request=5", Address));
        host.Render();
        var show = JSInterop.Invocations["abomTutorial.show"][^1].Arguments;
        Assert.Equal("[data-abom-request-open='5'] [data-abom-session]", show[0]);
        Assert.Equal("[data-abom-session-tab]", show[5]);
    }

    [Fact]
    public async Task WithNoSessionWorkedTheLessonKeepsItsReadOnlyExample()
    {
        Answer("api/query-requests", """{"requests":[{"rowId":2,"title":"Unworked"}]}""");
        Answer("api/query-requests/2/sessions", """{"sessions":[{"rowId":3,"state":"running"}]}""");
        var (_, host) = await StartAt("new-rule", "tests");

        host.WaitForAssertion(() =>
        {
            Assert.EndsWith("/codeql?tab=requests", Address);
            Assert.NotNull(host.Find("[data-abom-tutorial-preview]"));
        });
    }

    // The step a reader has just reached is not ready until its own target was found; the last step's was.
    [Fact]
    public async Task AStepJustReachedIsNotReadyOnThePreviousStepsTarget()
    {
        var release = Withhold("api/query-requests");
        var (tutorial, host) = await StartAt("new-rule", "author");
        host.WaitForAssertion(() => Assert.NotEmpty(JSInterop.Invocations["abomTutorial.show"]));
        var generation = (int)JSInterop.Invocations["abomTutorial.show"][^1].Arguments[2]!;
        await host.InvokeAsync(() => host.Instance.TargetChanged(generation, "ready"));
        Assert.False(host.Find("[data-abom-tutorial-next]").HasAttribute("disabled"));

        await host.InvokeAsync(tutorial.Next);

        Assert.Equal("tests", tutorial.Step!.Id);
        Assert.Equal("loading", host.Find("[data-abom-tutorial-coach]").GetAttribute("data-abom-tutorial-ready"));
        Assert.True(host.Find("[data-abom-tutorial-next]").HasAttribute("disabled"));
        release();
    }

    // The newest run is the one a lesson about runs opens; with none it shows the list it would be in.
    [Fact]
    public async Task ALessonAboutRunsOpensTheNewestRun()
    {
        Answer("api/runs", """{"runs":[{"rowId":3,"state":"complete"},{"rowId":7,"state":"complete"}]}""");
        var (_, host) = await StartAt("lifecycle", "run");
        host.WaitForAssertion(() => Assert.EndsWith("/codeql?tab=runs&run=7", Address));
    }
}
