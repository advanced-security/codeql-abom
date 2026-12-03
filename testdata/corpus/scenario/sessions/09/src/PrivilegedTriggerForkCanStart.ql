/**
 * @name Privileged trigger a fork can start
 * @description Privileged workflow triggers that forks can start require review of how they handle pull request content.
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
select event, "A privileged workflow trigger can be started by a fork."
