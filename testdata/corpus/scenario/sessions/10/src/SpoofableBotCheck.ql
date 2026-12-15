/**
 * @name Spoofable bot check on GitHub actors
 * @description Trusting a bot by the initiating or triggering actor can give untrusted changes bot privileges.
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
  result = "github\\s*(?:\\.\\s*(?:actor|triggering_actor)|\\[\\s*'(?:actor|triggering_actor)'\\s*\\])"
}

private string botPattern() {
  result = "'(?:[a-z0-9-]+\\[bot\\]|[a-z0-9-]+-bot|dependabot|renovate)'"
}

bindingset[condition]
private predicate botCheck(string condition) {
  exists(string comparison, int offset, string prefix |
    comparison =
      condition.regexpFind(
        "(?i)(?<![a-z0-9_.\\]])(?:" + actorPattern() + "\\s*==\\s*" + botPattern() +
          "|" + botPattern() + "\\s*==\\s*" + actorPattern() + "(?![a-z0-9_.\\[])|" +
          "startswith\\s*\\(\\s*" + actorPattern() + "\\s*,\\s*" + botPattern() +
          "\\s*\\))",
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
  botCheck(condition.getCondition())
select value, "This condition trusts a spoofable GitHub actor bot check."
