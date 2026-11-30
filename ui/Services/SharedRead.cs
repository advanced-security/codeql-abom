namespace Abom.WebAssembly.Services;

/// <summary>One read shared by every caller; a failed read answers null and is not kept, so the next caller asks again.</summary>
public sealed class SharedRead<T>(Func<Task<T?>> read) where T : class
{
    private Task<T?>? _reading;

    // Advanced by every read begun and every answer adopted, so only the newest is kept.
    private int _generation;

    /// <summary>The newest answer, or null while nothing has been read.</summary>
    public T? Value { get; private set; }

    /// <summary>Raised when an answer is kept.</summary>
    public event Action? Changed;

    public Task<T?> ReadAsync()
    {
        if (_reading is null or { IsFaulted: true } or { IsCanceled: true } or { IsCompletedSuccessfully: true, Result: null })
        {
            _reading = Keep();
        }
        return _reading;
    }

    /// <summary>Reads again, because something has just changed what the answer would be.</summary>
    public Task<T?> RefreshAsync() => _reading = Keep();

    /// <summary>Keeps an answer that arrived another way, such as in reply to a control.</summary>
    public void Adopt(T value)
    {
        _generation++;
        _reading = Task.FromResult<T?>(value);
        Value = value;
        Changed?.Invoke();
    }

    private async Task<T?> Keep()
    {
        var generation = ++_generation;
        var answer = await read();
        // A read begun later, or an answer adopted since, is newer than this one.
        if (answer is not null && generation == _generation)
        {
            Value = answer;
            Changed?.Invoke();
        }
        return answer;
    }
}
