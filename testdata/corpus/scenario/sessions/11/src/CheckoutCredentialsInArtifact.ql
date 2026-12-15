/**
 * @name Checkout keeps its credential in an uploaded artifact
 * @description Uploading a checkout with persisted credentials can expose its token to artifact readers.
 * @kind problem
 * @problem.severity error
 * @security-severity 7.5
 * @precision high
 * @id acme/checkout-credentials-in-artifact
 * @tags security
 *       external/cwe/cwe-522
 */

import actions

bindingset[path]
private string workspacePath(string path) {
  result =
    path.trim()
        .regexpReplaceAll("^\\$\\{\\{\\s*github\\.workspace\\s*\\}\\}", ".")
        .regexpReplaceAll("^(\\./)+", "")
        .regexpReplaceAll("/(\\./)+", "/")
        .regexpReplaceAll("/\\.$", "")
        .regexpReplaceAll("/+$", "")
        .regexpReplaceAll("^\\.$", "") and
  not result.regexpMatch("(^|.*/)\\.\\.(/.*|$)") and
  not result.regexpMatch(".*[\\$*?\\[\\]{}].*") and
  not result.matches("/%")
}

private string checkoutDirectory(UsesStep checkout) {
  result = workspacePath(checkout.getArgument("path"))
  or
  not exists(checkout.getArgument("path")) and result = ""
}

bindingset[parent, child]
private predicate containsPath(string parent, string child) {
  parent = "" or child = parent or child.indexOf(parent + "/") = 0
}

private string credentialFile(UsesStep checkout) {
  if checkoutDirectory(checkout) = ""
  then result = ".git/config"
  else result = checkoutDirectory(checkout) + "/.git/config"
}

bindingset[upload, credential]
private predicate excludesCredential(UsesStep upload, string credential) {
  exists(string line, string excluded |
    line = upload.getArgument("path").splitAt("\n").trim() and
    line.indexOf("!") = 0 and
    excluded = workspacePath(line.suffix(1).regexpReplaceAll("/\\*\\*$", "")) and
    containsPath(excluded, credential)
  )
}

from UsesStep checkout, UsesStep upload, string line, string path, string credential
where
  checkout.getCallee().toLowerCase() = "actions/checkout" and
  not checkout.getArgument("persist-credentials").toLowerCase() = "false" and
  upload = checkout.getAFollowingStep() and
  upload.getEnclosingJob() = checkout.getEnclosingJob() and
  upload.getCallee().toLowerCase() = "actions/upload-artifact" and
  line = upload.getArgument("path").splitAt("\n").trim() and
  line != "" and
  not line.startsWith("!") and
  path = workspacePath(line) and
  credential = credentialFile(checkout) and
  containsPath(path, credential) and
  not excludesCredential(upload, credential)
select upload.getCalleeNode(), "This artifact may contain a checkout credential."
