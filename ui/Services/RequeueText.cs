namespace Abom.WebAssembly.Services;

/// <summary>What putting work back in the queue did, in the same words wherever it is put back.</summary>
public static class RequeueText
{
    public static string PutBack(int n) => $"{n:N0} put back";

    public static string NamesNoRepository(int n) => $"{n:N0} naming no repository, left unavailable";

    public static string Expedited(int n) => $"{n:N0} moved to the front of the queue";
}
