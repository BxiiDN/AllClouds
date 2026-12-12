using System;
using System.Collections.Generic;
using System.Text;

namespace AllCloud.Services;

/// <summary>Minimal reader/writer for Valve's text KeyValues format (.vdf/.acf).</summary>
public sealed class VdfNode
{
    public string? Value;
    public List<KeyValuePair<string, VdfNode>> Children = new();

    public VdfNode? this[string key]
    {
        get
        {
            foreach (var kv in Children)
                if (string.Equals(kv.Key, key, StringComparison.OrdinalIgnoreCase)) return kv.Value;
            return null;
        }
    }

    public string? Str(string key) => this[key]?.Value;

    public static VdfNode Parse(string text)
    {
        int i = 0;
        var root = new VdfNode();
        ParseInto(root, text, ref i);
        return root;
    }

    private static void ParseInto(VdfNode node, string s, ref int i)
    {
        while (true)
        {
            SkipWs(s, ref i);
            if (i >= s.Length) return;
            if (s[i] == '}') { i++; return; }
            var key = ReadToken(s, ref i);
            SkipWs(s, ref i);
            if (i < s.Length && s[i] == '{')
            {
                i++;
                var child = new VdfNode();
                ParseInto(child, s, ref i);
                node.Children.Add(new(key, child));
            }
            else
            {
                node.Children.Add(new(key, new VdfNode { Value = ReadToken(s, ref i) }));
            }
        }
    }

    private static void SkipWs(string s, ref int i)
    {
        while (i < s.Length)
        {
            if (char.IsWhiteSpace(s[i])) { i++; continue; }
            if (s[i] == '/' && i + 1 < s.Length && s[i + 1] == '/') { while (i < s.Length && s[i] != '\n') i++; continue; }
            break;
        }
    }

    private static string ReadToken(string s, ref int i)
    {
        var sb = new StringBuilder();
        if (i < s.Length && s[i] == '"')
        {
            i++;
            while (i < s.Length && s[i] != '"')
            {
                if (s[i] == '\\' && i + 1 < s.Length) { i++; sb.Append(s[i] switch { 'n' => '\n', 't' => '\t', _ => s[i] }); }
                else sb.Append(s[i]);
                i++;
            }
            i++;
        }
        else
        {
            while (i < s.Length && !char.IsWhiteSpace(s[i]) && s[i] != '{' && s[i] != '}') sb.Append(s[i++]);
        }
        return sb.ToString();
    }

    public string Serialize(string rootKey)
    {
        var sb = new StringBuilder();
        Write(sb, rootKey, this, 0);
        return sb.ToString();
    }

    private static string Esc(string v) => v.Replace("\\", "\\\\").Replace("\"", "\\\"");

    private static void Write(StringBuilder sb, string key, VdfNode n, int depth)
    {
        var ind = new string('\t', depth);
        if (n.Value != null) { sb.Append(ind).Append('"').Append(Esc(key)).Append("\"\t\t\"").Append(Esc(n.Value)).Append("\"\n"); return; }
        sb.Append(ind).Append('"').Append(Esc(key)).Append("\"\n").Append(ind).Append("{\n");
        foreach (var c in n.Children) Write(sb, c.Key, c.Value, depth + 1);
        sb.Append(ind).Append("}\n");
    }
}
