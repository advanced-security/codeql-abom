namespace Abom.WebAssembly.Services;

/// <summary>Marks every non-GET as a control, which a cross-site form cannot send, and holds controls back during a read-only tutorial.</summary>
public sealed class ControlRequestHandler(TutorialService tutorial, ControlAnswers? answers = null) : DelegatingHandler
{
    public const string Header = "X-Abom-Control";

    protected override async Task<HttpResponseMessage> SendAsync(
        HttpRequestMessage request, CancellationToken cancellationToken)
    {
        if (request.Method == HttpMethod.Get || request.Method == HttpMethod.Head)
        {
            return await base.SendAsync(request, cancellationToken);
        }
        if (tutorial.IsReadOnly)
        {
            const string reason = "Exit the tutorial before changing data or starting work. This walkthrough is read-only.";
            tutorial.Report(reason);
            throw new HttpRequestException(reason);
        }
        request.Headers.Remove(Header);
        request.Headers.Add(Header, "1");
        using var busy = tutorial.BlockStart("Wait for the current operation to finish before starting a tutorial.");
        var response = await base.SendAsync(request, cancellationToken);
        // Signing in and out is not a control the role decides, and asked who you are once signed
        // out, ABOM would send you straight back to sign in.
        if (request.RequestUri?.AbsolutePath.StartsWith("/auth/", StringComparison.Ordinal) != true)
        {
            answers?.Report();
        }
        return response;
    }
}
