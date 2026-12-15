/**
 * @name Spoofable bot check on github.actor
 * @description Trusting a bot by github.actor lets someone triggering a run inherit that trust.
 * @kind problem
 * @problem.severity warning
 * @security-severity 6.5
 * @precision high
 * @id acme/spoofable-bot-check
 * @tags security
 *       external/cwe/cwe-290
 */

import actions

private string actorPattern() {
  result = "github\\s*(?:\\.\\s*actor|\\[\\s*'actor'\\s*\\])"
}

private string botPattern() {
  result = "'(?:[a-z0-9-]+\\[bot\\]|[a-z0-9-]+-bot|dependabot|renovate)'"
}

bindingset[condition]
private predicate botEquality(string condition) {
  exists(string comparison, int offset, string prefix |
    comparison =
      condition.regexpFind(
        "(?i)(?<![a-z0-9_.\\]])(?:" + actorPattern() + "\\s*==\\s*" + botPattern() +
          "|" + botPattern() + "\\s*==\\s*" + actorPattern() + "(?![a-z0-9_.\\[]))",
        _, offset
      ) and
    prefix = condition.prefix(offset) and
    prefix.regexpMatch("(?s)(?:[^']|'(?:[^']|'')*+')*") and
    not prefix.regexpMatch("(?s).*!\\s*\\([^)]*") and
    not prefix.regexpMatch("(?s).*!\\s*")
  )
}

from If condition, ScalarValue value
where
  value = condition.getConditionExpr().getParentNode() and
  botEquality(condition.getCondition())
select value, "This condition trusts a spoofable github.actor bot check."
