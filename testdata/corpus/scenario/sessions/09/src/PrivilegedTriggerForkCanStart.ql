/**
 * @name Privileged trigger a fork can start
 * @description A fork can cause a privileged workflow to run, so its handling of pull request content needs review.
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
select event, "Privileged workflow trigger can be caused by a fork."
