namespace Abom.WebAssembly.Services;

/// <summary>
/// Says a control has been answered. The server reads a GitHub role again only before a change, so
/// that is when what you may do can have changed.
/// </summary>
public sealed class ControlAnswers
{
    public event Action? Answered;

    public void Report() => Answered?.Invoke();
}
