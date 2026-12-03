/**
 * @name Spoofable bot check on github.actor
 * @description Trusting a bot based on github.actor can allow another user to run changes with bot trust.
 * @kind problem
 * @problem.severity warning
 * @security-severity 6.5
 * @precision high
 * @id acme/spoofable-bot-check
 * @tags security
 *       external/cwe/cwe-290
 */

import actions

/** Holds for a comparison of the run actor with a bot account name. */
bindingset[condition]
predicate comparesActorToBot(string condition) {
  exists(string actor, string bot, string atom |
    actor = "github(\\.actor|\\['actor'\\])" and
    bot = "'([a-z0-9_-]+\\[bot\\]|[a-z0-9_-]+-bot|dependabot|renovate)'" and
    atom = condition.toLowerCase().splitAt("&&").splitAt("||").trim()
        .regexpReplaceAll("^[\\s(]+", "")
        .regexpReplaceAll("[\\s)]+$", "") and
    (
      atom.regexpMatch(actor + "\\s*==\\s*" + bot) or
      atom.regexpMatch(bot + "\\s*==\\s*" + actor)
    )
  )
}

from If condition, ScalarValue value
where
  condition.getAChildNode() = value and
  comparesActorToBot(condition.getConditionExpr().getExpression())
select value, "Bot trust based on github.actor can be spoofed."
