/**
 * @name Spoofable bot check on workflow actors
 * @description Trusting a bot based on workflow actors can allow someone else to run changes with that bot's trust.
 * @kind problem
 * @problem.severity warning
 * @security-severity 6.5
 * @precision high
 * @id acme/spoofable-bot-check
 * @tags security
 *       external/cwe/cwe-290
 */

import actions

private predicate conditionText(string text) {
  text = any(If condition).getCondition().toLowerCase()
}

/**
 * Walk the condition, recording parenthesis depth outside Actions string literals.
 * Two adjacent single quotes represent a single quote inside a literal.
 */
private predicate scan(string text, int pos, int depth, int quoted) {
  conditionText(text) and
  (
    pos = 0 and depth = 0 and quoted = 0
    or
    exists(int prev, int oldDepth, int oldQuoted |
      scan(text, prev, oldDepth, oldQuoted) and
      prev < text.length() and
      (
        oldQuoted = 1 and text.substring(prev, prev + 2) = "''" and
        pos = prev + 2 and depth = oldDepth and quoted = 1
        or
        oldQuoted = 1 and text.charAt(prev) = "'" and
        text.substring(prev, prev + 2) != "''" and
        pos = prev + 1 and depth = oldDepth and quoted = 0
        or
        oldQuoted = 1 and text.charAt(prev) != "'" and
        pos = prev + 1 and depth = oldDepth and quoted = 1
        or
        oldQuoted = 0 and text.charAt(prev) = "'" and
        pos = prev + 1 and depth = oldDepth and quoted = 1
        or
        oldQuoted = 0 and text.charAt(prev) = "(" and
        pos = prev + 1 and depth = oldDepth + 1 and quoted = 0
        or
        oldQuoted = 0 and text.charAt(prev) = ")" and
        pos = prev + 1 and depth = oldDepth - 1 and quoted = 0
        or
        oldQuoted = 0 and not text.charAt(prev) = ["'", "(", ")"] and
        pos = prev + 1 and depth = oldDepth and quoted = 0
      )
    )
  )
}

/** A negation immediately before a group that encloses the comparison. */
private predicate enclosingNegation(string text, int comparison, int negation) {
  exists(int open, int level, int comparisonLevel |
    text.charAt(negation) = "!" and
    scan(text, negation, _, 0) and
    text.charAt(open) = "(" and
    negation < open and open < comparison and
    text.substring(negation + 1, open).regexpMatch("[\\s!]*") and
    scan(text, open, level, 0) and
    scan(text, comparison, comparisonLevel, 0) and
    comparisonLevel > level and
    not exists(int close |
      open < close and close < comparison and
      text.charAt(close) = ")" and scan(text, close, level + 1, 0)
    )
  )
}

/** A negation directly applied to an expression, rather than a surrounding group. */
private predicate directNegation(string text, int start, int negation) {
  text.charAt(negation) = "!" and
  scan(text, negation, _, 0) and
  scan(text, start, _, 0) and
  negation < start and
  text.substring(negation + 1, start).regexpMatch("[\\s!]*")
}

private predicate trustsBot(string text) {
  exists(string comparison, int start |
    comparison = text.regexpFind(
      "(?<![a-z0-9_.-])(?:github\\.(?:actor|triggering_actor)\\s*(?:==|!=)\\s*'[a-z0-9_-]+\\[bot\\]'|'[a-z0-9_-]+\\[bot\\]'\\s*(?:==|!=)\\s*github\\.(?:actor|triggering_actor))(?![a-z0-9_.-])",
      _, start
    ) and
    scan(text, start, _, 0) and
    (
      comparison.contains("!=") and
      count(int negation | enclosingNegation(text, start, negation)) % 2 = 1
      or
      not comparison.contains("!=") and
      count(int negation | enclosingNegation(text, start, negation)) % 2 = 0
    )
  )
  or
  exists(string call, int start |
    call = text.regexpFind(
      "(?<![a-z0-9_.-])startswith\\s*\\(\\s*github\\.actor\\s*,",
      _, start
    ) and
    scan(text, start, _, 0) and
    count(int negation |
      enclosingNegation(text, start, negation) or directNegation(text, start, negation)
    ) % 2 = 0
  )
}

from If condition, ScalarValue value
where
  value = condition.getAChildNode() and
  trustsBot(condition.getCondition().toLowerCase())
select value, "Bot check trusts github.actor instead of the pull request author."
