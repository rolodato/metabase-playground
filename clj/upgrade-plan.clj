;; This script asks a jar's own Liquibase what it thinks of an app DB (MB_DB_* env): the changesets it would run
;; at start (unrun, or runOnChange with a new checksum), and the changelog rows it does not know ("unexpected": what
;; `migrate down` from the newer jar has to remove before this jar runs on the DB). Prints {"changesets": [...]} as
;; JSON on stdout; the log goes to stderr (jarCLJAt's log4j2-stderr.xml).
;; ponytail: internal Metabase namespaces (present in 58+ jars); swap for an upstream `migrate plan` when there is one.
(require '[metabase.app-db.liquibase :as l] '[metabase.app-db.core :as mdb] '[cheshire.core :as json])
(import '(liquibase LabelExpression) '(liquibase.change.custom CustomChangeWrapper))
(defn- cs [kind id file flags comment] {:kind kind :id id :file file :flags flags :comment comment})
(let [run     (l/with-liquibase [lb (mdb/data-source)]
                (vec (for [c (.listUnrunChangeSets lb nil (LabelExpression.))]
                       (cs "run" (.getId c) (.getFilePath c)
                           (->> [(when (instance? CustomChangeWrapper (first (.getChanges c))) "custom")
                                 (when (.isRunOnChange c) "runOnChange")]
                                (remove nil?) (clojure.string/join " "))
                           (or (.getComments c) (.getDescription c))))))
      unknown (l/with-liquibase [lb (mdb/data-source)]
                (vec (for [r (.listUnexpectedChangeSets lb nil (LabelExpression.))]
                       (cs "unknown" (.getId r) (.getChangeLog r) "" (or (.getComments r) (.getDescription r))))))]
  (println (json/generate-string {:changesets (into run unknown)})))
(shutdown-agents)
(System/exit 0)
