---
id: selected-projects
project_ids: [10, 11, 13]
profile: review
sandbox_template: gitlab-review
git_clone_filter: "blob:none"
services: [gitlab, redmine]
language: de
notes:
  success: "✅ Prüfung abgeschlossen. Bestätigte Befunde: {{ .FindingsCount }}."
  fail: "⚠️ Die automatische Prüfung konnte nicht abgeschlossen werden."
---

# Project review instructions

Add the review rules for projects 10, 11 and 13 here.
