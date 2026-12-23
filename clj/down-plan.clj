;; This script is `migrate down` without the doing: the current jar computes the rollback exactly as its `migrate down`
;; would (Metabase's own rollback-plan, against the previous recorded major in databasechangelog_version) and prints it.
;; Verified against a real `migrate down` 2026-12-17 (64 -> 66 scratch DB: planned 830 drop + 1 keep, removed 830).
;; Prints {"major": n or null, "changesets": [...]} as JSON on stdout; the log goes to stderr.
;; ponytail: private vars (rollback.clj, in 64.12+ and 66 jars); swap for an upstream `migrate down --dry-run`.
(require '[metabase.app-db.liquibase :as l] '[metabase.app-db.core :as mdb] '[cheshire.core :as json]
         '[metabase.app-db.liquibase.versions :as v] '[metabase.app-db.liquibase.rollback :as rb])
(with-open [conn (.getConnection (mdb/data-source))]
  (l/with-liquibase [lb conn]
    (let [deps  (v/recorded-deployments conn (.getDatabase lb))
          major (v/previous-recorded-major deps false)
          plan  (when major
                  (#'rb/rollback-plan conn (l/changelog-table-name lb) (#'rb/deployments-with-major deps major) major))]
      (println (json/generate-string
                {:major      major
                 :changesets (for [[kind ks] [["drop" (:changesets-to-drop plan)] ["keep" (:changesets-to-retain plan)]]
                                   [file _author id] (sort ks)]
                               {:kind kind :id id :file file})})))))
(shutdown-agents)
(System/exit 0)
