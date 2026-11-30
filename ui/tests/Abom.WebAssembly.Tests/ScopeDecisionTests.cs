using System.Net;
using Bunit;
using Xunit;

namespace Abom.WebAssembly.Tests;

/// <summary>
/// A declaration drives discovery only under a signed decision that still matches it. The pages that
/// count what is yours say when the one on record does not, and Settings lets you decide it as it stands.
/// </summary>
public class ScopeDecisionTests : AbomTestContext
{
    private const string Identity = """
        {"authenticated":true,"login":"octocat","host":"github.com","verifiedAt":"2026-09-04T02:12:00Z",
         "problem":null,"canReadMemberships":true,
         "accounts":[{"owner":"acme","kind":"organization","role":"admin","canDeclare":true}]}
        """;

    private const string DeclaresAcme = """
        [{"owner":"acme","kind":"organization","enabled":true,"includesOnly":false,"includes":[],
          "declaredAt":"2026-09-07T00:00:00Z","declaredBy":"interface","state":"unknown"}]
        """;

    private const string Unsigned = """
        {"state":"unsigned","reason":"no recorded decision shows that saving it was allowed"}
        """;

    private const string Signed = """
        {"state":"signed","decidedBy":"local operator","decidedAt":"2026-09-07T00:00:00Z"}
        """;

    private void Serve(string decision)
    {
        // Registered before the declaration, whose path the decision's path also contains.
        Answer("api/owned-scope/decision", decision);
        Answer("api/owned-scope", DeclaresAcme);
        Answer("api/owner-candidates", "[]");
        Answer("api/accounts", Identity);
        Answer("api/summary", "{}");
    }

    // An unconfirmed declaration otherwise reads as an empty one, so the Dashboard says so, and where.
    [Fact]
    public void TheDashboardSaysTheDeclarationIsNotConfirmed()
    {
        Serve(Unsigned);

        var cut = Render<Pages.Home>();

        cut.WaitForAssertion(() => Assert.NotEmpty(cut.FindAll("[data-abom-declaration-state='unsigned']")));
        Assert.Equal("No recorded decision shows that saving it was allowed.",
            cut.Find("[data-abom-declaration-reason]").TextContent.Trim());
        Assert.Equal("/settings#declared-accounts", cut.Find("[data-abom-declaration-state] a").GetAttribute("href"));
    }

    [Fact]
    public void ASignedDeclarationNeedsNothingSaid()
    {
        Serve(Signed);

        var cut = Render<Pages.Settings>();

        cut.WaitForAssertion(() => Assert.Contains("acme", cut.Markup));
        Assert.Empty(cut.FindAll("[data-abom-declaration-state]"));
        Assert.Empty(cut.FindAll("[data-abom-confirm-scope]"));
    }

    // Not being able to read the decision is not evidence against the declaration.
    [Fact]
    public void ADecisionThatCannotBeReadClaimsNothing()
    {
        Fail("api/owned-scope/decision", HttpStatusCode.InternalServerError);
        Serve(Unsigned);

        var cut = Render<Pages.Settings>();

        cut.WaitForAssertion(() => Assert.Contains("acme", cut.Markup));
        Assert.Empty(cut.FindAll("[data-abom-declaration-state]"));
    }

    // Confirming signs the declaration on record as it stands, so it sends exactly what is stored,
    // and reads the decision again rather than assuming the server agreed.
    [Fact]
    public void ConfirmSendsTheDeclarationAsItStandsAndReadsTheDecisionAgain()
    {
        Serve(Unsigned);
        AnswerWrite("api/owned-scope", DeclaresAcme);

        var cut = Render<Pages.Settings>();
        cut.WaitForAssertion(() => Assert.NotEmpty(cut.FindAll("[data-abom-confirm-scope]")));
        var readsBefore = Sent.Count(r => r.Method == "GET" && r.Url.EndsWith("api/owned-scope/decision", StringComparison.Ordinal));

        cut.Find("[data-abom-confirm-scope]").Click();

        cut.WaitForAssertion(() => Assert.True(
            Sent.Count(r => r.Method == "GET" && r.Url.EndsWith("api/owned-scope/decision", StringComparison.Ordinal)) > readsBefore));
        var put = Assert.Single(Sent, r => r.Method == "PUT");
        Assert.EndsWith("api/owned-scope", put.Url, StringComparison.Ordinal);
        Assert.Contains("\"acme\"", put.Body, StringComparison.Ordinal);
    }

    // A refused confirmation says why where it was pressed.
    [Fact]
    public void ARefusedConfirmationSaysWhy()
    {
        Serve(Unsigned);
        RefuseWrite("api/owned-scope", HttpStatusCode.Forbidden, "your role on acme cannot declare it");

        var cut = Render<Pages.Settings>();
        cut.WaitForAssertion(() => Assert.NotEmpty(cut.FindAll("[data-abom-confirm-scope]")));
        cut.Find("[data-abom-confirm-scope]").Click();

        cut.WaitForAssertion(() => Assert.Contains("your role on acme cannot declare it",
            cut.Find("[data-abom-confirm-error]").TextContent, StringComparison.Ordinal));
    }
}
