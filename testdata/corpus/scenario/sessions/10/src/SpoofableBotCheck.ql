/**
 * @name Spoofable bot check on run actors
 * @description Trusting a bot based on a run actor can allow another user to run changes with bot trust.
 * @kind problem
 * @problem.severity warning
 * @security-severity 6.5
 * @precision high
 * @id acme/spoofable-bot-check
 * @tags security
 *       external/cwe/cwe-290
 */

import actions

/** Holds for a positive equality or prefix check of a run actor against a bot name. */
bindingset[condition]
predicate comparesActorToBot(string condition) {
  exists(string actor, string bot, string atom |
    actor = "github(\\.(actor|triggering_actor)|\\['(actor|triggering_actor)'\\])" and
    bot = "'([a-z0-9_-]+\\[bot\\]|[a-z0-9_-]+-bot|dependabot|renovate)'" and
    atom = condition.toLowerCase().splitAt("&&").splitAt("||").trim()
        .regexpReplaceAll("^[\\s(]+", "")
        .regexpReplaceAll("[\\s)]+$", "") and
    (
      atom.regexpMatch(actor + "\\s*==\\s*" + bot) or
      atom.regexpMatch(bot + "\\s*==\\s*" + actor) or
      atom.regexpMatch("startswith\\(\\s*" + actor + "\\s*,\\s*" + bot)
    )
  )
}

from If condition, ScalarValue value
where
  condition.getAChildNode() = value and
  comparesActorToBot(condition.getConditionExpr().getExpression())
select value, "Bot trust based on a run actor can be spoofed."
