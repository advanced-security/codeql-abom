/**
 * @name Checkout keeps its credential in an uploaded artifact
 * @description Uploading a checkout with persisted credentials can expose its token.
 * @kind problem
 * @problem.severity error
 * @security-severity 7.5
 * @precision high
 * @id acme/checkout-credentials-in-artifact
 * @tags security
 *       external/cwe/cwe-522
 */

import actions

/** Converts a statically known workspace-relative path to a canonical form. */
bindingset[path]
string workspacePath(string path) {
  exists(string p |
    p = path.trim()
      .regexpReplaceAll("^\\$\\{\\{\\s*github\\.workspace\\s*\\}\\}", ".")
      .regexpReplaceAll("^(\\./)+", "")
      .regexpReplaceAll("/+$", "") and
    (
      p = "" and path.trim().regexpMatch("(\\./)+") and result = "."
      or
      p != "" and
      p.regexpMatch("[a-zA-Z0-9_.\\-/]+") and
      not p.splitAt("/") = ".." and
      result = p
    )
  )
}

bindingset[parent, child]
predicate containsPath(string parent, string child) {
  parent = "." or child = parent or child.indexOf(parent + "/") = 0
}

/** Resolves a literal upload path or a recursive glob rooted at one. */
bindingset[path]
string uploadPath(string path) {
  if path = "**"
  then result = "."
  else
    if path.matches("%/**")
    then result = workspacePath(path.substring(0, path.length() - 3))
    else result = workspacePath(path)
}

string checkoutGitPath(UsesStep checkout) {
  if exists(checkout.getArgument("path"))
  then
    exists(string path |
      path = workspacePath(checkout.getArgument("path")) |
      if path = "." then result = ".git" else result = path + "/.git"
    )
  else result = ".git"
}

bindingset[upload, gitPath]
predicate selectsGit(UsesStep upload, string gitPath) {
  exists(string line, string path |
    line = upload.getArgument("path").splitAt("\n").trim() and
    not line.matches("!%") and
    path = uploadPath(line) and
    (containsPath(path, gitPath) or containsPath(gitPath, path))
  ) and
  not exists(string line, string excluded |
    line = upload.getArgument("path").splitAt("\n").trim() and
    line.matches("!%") and
    excluded = uploadPath(line.substring(1, line.length())) and
    containsPath(excluded, gitPath)
  )
}

from UsesStep checkout, UsesStep upload, string gitPath
where
  checkout.getCallee().toLowerCase() = "actions/checkout" and
  upload.getCallee().toLowerCase() = "actions/upload-artifact" and
  checkout.getContainer() = upload.getContainer() and
  checkout.getEnclosingJob() = upload.getEnclosingJob() and
  upload = checkout.getAFollowingStep() and
  not checkout.getArgument("persist-credentials").toLowerCase() = "false" and
  gitPath = checkoutGitPath(checkout) and
  selectsGit(upload, gitPath)
select upload.getCalleeNode(), "The uploaded artifact can contain persisted checkout credentials."
