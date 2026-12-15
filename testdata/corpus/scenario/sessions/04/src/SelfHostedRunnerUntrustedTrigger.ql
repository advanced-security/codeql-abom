/**
 * @name Self-hosted runner reached by an untrusted trigger
 * @description A self-hosted runner reached by a pull request or comment trigger may retain attacker-controlled code between jobs.
 * @kind problem
 * @problem.severity warning
 * @security-severity 7.0
 * @precision medium
 * @id acme/self-hosted-runner-untrusted-trigger
 * @tags security
 *       external/cwe/cwe-284
 */

import actions
import codeql.actions.ast.internal.Ast
import codeql.actions.ast.internal.Yaml

private predicate untrustedEvent(Event event) {
  event.getName() =
    [
      "pull_request", "pull_request_target", "issue_comment", "pull_request_review",
      "pull_request_review_comment", "pull_request_review_thread"
    ]
}

private predicate runnerLabel(Job job, ScalarValue label) {
  exists(YamlMappingLikeNode runsOn |
    runsOn = job.(JobImpl).getNode().lookup("runs-on") and
    (
      label.(ScalarValueImpl).getNode() = runsOn.getNode(_) and
      not label.(ScalarValueImpl).getNode() = runsOn.getNode("group") and
      not runsOn instanceof YamlMapping
      or
      label.(ScalarValueImpl).getNode() =
        runsOn.getNode("labels").(YamlMappingLikeNode).getNode(_)
    )
  )
}

private predicate isSelfHosted(ScalarValue label) {
  label.getValue().toLowerCase() = "self-hosted"
  or
  exists(MatrixExpressionImpl expr |
    expr.getParentNode() = label and
    expr.getLiteralValues().toLowerCase() = "self-hosted"
  )
}

from Job job, ScalarValue label
where
  untrustedEvent(job.getATriggerEvent()) and
  runnerLabel(job, label) and
  isSelfHosted(label)
select label, "This self-hosted runner can be reached by an untrusted trigger."
