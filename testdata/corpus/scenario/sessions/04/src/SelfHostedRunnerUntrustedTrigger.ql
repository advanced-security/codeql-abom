/**
 * @name Self-hosted runner reached by an untrusted trigger
 * @description A self-hosted runner triggered by a pull request or its comments can retain untrusted code for subsequent jobs.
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

private predicate isRunnerLabel(YamlNode labels, YamlNode label) {
  label = labels.(YamlScalar) or
  label = labels.(YamlSequence).getElementNode(_)
}

from Job job, ScalarValue label, YamlNode runsOn
where
  job.getWorkflow().getOn().getAnEvent().getName() =
    ["pull_request", "pull_request_target", "issue_comment", "pull_request_review",
      "pull_request_review_comment"] and
  runsOn = job.(JobImpl).getNode().lookup("runs-on") and
  (
    isRunnerLabel(runsOn, label.(ScalarValueImpl).getNode()) or
    isRunnerLabel(runsOn.(YamlMapping).lookup("labels"), label.(ScalarValueImpl).getNode())
  ) and
  label.getValue().toLowerCase() = "self-hosted"
select label, "A self-hosted runner can be reached by an untrusted trigger."
