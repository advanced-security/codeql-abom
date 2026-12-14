using System.Net;
using System.Net.Http.Json;
using System.Text.Json;
using Abom.WebAssembly.Models;
using Microsoft.AspNetCore.Components;

namespace Abom.WebAssembly.Services;

/// <summary>
/// Sends the browser to ABOM's sign-in page when the API says a session is needed, remembering where
/// it was. Only a problem whose code says so does this; any other refusal is the page's to explain.
/// It never starts signing in itself: these requests are the interface's own, and a session that
/// ended unused, or was signed out, would be signed straight back in with nobody there. The page
/// says why and waits for the person.
/// </summary>
public sealed class SignInRequestHandler(NavigationManager navigation) : DelegatingHandler
{
    protected override async Task<HttpResponseMessage> SendAsync(
        HttpRequestMessage request, CancellationToken cancellationToken)
    {
        var response = await base.SendAsync(request, cancellationToken);
        if (response.StatusCode != HttpStatusCode.Unauthorized)
        {
            return response;
        }
        await response.Content.LoadIntoBufferAsync(cancellationToken);
        ApiProblem? problem = null;
        try
        {
            problem = await response.Content.ReadFromJsonAsync<ApiProblem>(cancellationToken);
        }
        catch (JsonException)
        {
            // Not the server's problem shape, so not its sign-in refusal either.
        }
        if (problem is not { Code: "sign-in-required" })
        {
            return response;
        }
        var page = SignInPage(problem.Login);
        var here = "/" + navigation.ToBaseRelativePath(navigation.Uri);
        var joiner = page.Contains('?') ? "&" : "?";
        navigation.NavigateTo(page.TrimStart('/') + joiner + "return=" + Uri.EscapeDataString(here), forceLoad: true);
        return response;
    }

    /// <summary>The sign-in page the problem names, if it is ABOM's own; otherwise ABOM's plain one.</summary>
    private static string SignInPage(string? login) =>
        login is not null && (login == "/auth/" || login.StartsWith("/auth/?", StringComparison.Ordinal))
            ? login
            : "/auth/";
}
