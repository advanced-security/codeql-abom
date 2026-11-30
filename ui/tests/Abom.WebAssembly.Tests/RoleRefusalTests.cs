using Bunit;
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
}
