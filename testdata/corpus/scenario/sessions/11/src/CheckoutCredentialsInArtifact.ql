/**
 * @name Checkout keeps its credential in an uploaded artifact
 * @description Uploading a checkout with hidden files can expose its persisted credential.
 * @kind problem
 * @problem.severity error
 * @security-severity 7.5
 * @precision high
 * @id acme/checkout-credentials-in-artifact
 * @tags security
 *       external/cwe/cwe-522
 */

import actions
import codeql.actions.ast.internal.Yaml

string release(UsesStep step) {
  result = step.getVersion() and result.regexpMatch("v[0-9]+(\\.[0-9]+){0,2}")
  or
  step.getVersion().regexpMatch("[0-9a-fA-F]{40}") and
  exists(YamlComment comment |
    comment.getLocation().getFile() = step.getCalleeNode().getLocation().getFile() and
    comment.getLocation().getStartLine() = step.getCalleeNode().getLocation().getEndLine() and
    comment.getLocation().getStartColumn() > step.getCalleeNode().getLocation().getEndColumn() and
    result = comment.getText().regexpCapture(".*\\b(v[0-9]+\\.[0-9]+\\.[0-9]+)\\b.*", 1)
  )
}

predicate includesHidden(UsesStep upload) {
  exists(string version, int major |
    version = release(upload) and
    major = version.regexpCapture("v([0-9]+).*", 1).toInt() and
    (
      major < 3
      or
      major = 3 and
      version.regexpMatch("v3\\.[0-9]+(\\.[0-9]+)?") and
      version.regexpCapture("v3\\.([0-9]+).*", 1).toInt() < 2
      or
      major = 4 and
      version.regexpMatch("v4\\.[0-9]+(\\.[0-9]+)?") and
      version.regexpCapture("v4\\.([0-9]+).*", 1).toInt() < 4
      or
      major >= 3 and
      upload.getArgument("include-hidden-files").toLowerCase() = "true"
    )
  )
}

bindingset[path]
string normalizedPath(string path) {
  result =
    path.trim()
        .regexpReplaceAll("^\\$\\{\\{\\s*github\\.workspace\\s*\\}\\}", ".")
        .regexpReplaceAll("^\\./", "")
        .regexpReplaceAll("/+$", "")
}

predicate uploadsCheckout(UsesStep checkout, UsesStep upload) {
  exists(string checkoutPath, string uploadPath, string pathLine |
    (
      checkoutPath = normalizedPath(checkout.getArgument("path"))
      or
      not exists(checkout.getArgument("path")) and checkoutPath = "."
    ) and
    pathLine = upload.getArgument("path").splitAt("\n").trim() and
    pathLine != "" and
    uploadPath = normalizedPath(pathLine) and
    (
      uploadPath = [".", ""] or
      uploadPath = checkoutPath or
      checkoutPath.matches(uploadPath + "/%")
    )
  )
}

from UsesStep checkout, UsesStep upload
where
  checkout.getContainer() instanceof LocalJob and
  checkout.getCallee().toLowerCase() = "actions/checkout" and
  not checkout.getArgument("persist-credentials").toLowerCase() = "false" and
  upload = checkout.getAFollowingStep() and
  upload.getCallee().toLowerCase() = "actions/upload-artifact" and
  includesHidden(upload) and
  uploadsCheckout(checkout, upload)
select upload.getCalleeNode(), "Artifact may expose the persisted checkout credential."
