/**
 * @name Privileged trigger a fork can start
 * @description A pull_request_target or workflow_run trigger can expose base repository credentials when handling pull request content.
 * @kind problem
 * @problem.severity recommendation
 * @security-severity 3.0
 * @precision low
 * @id acme/privileged-trigger-fork-can-start
 * @tags security
 *       external/cwe/cwe-284
 */

import actions

from Event event
where event.getName() = ["pull_request_target", "workflow_run"]
select event,
  "This privileged trigger can be caused by a fork; review how the workflow handles pull request content."
