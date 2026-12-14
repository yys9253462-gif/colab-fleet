import { resetNodeLabels } from "./format";
import { clearNodeSnapshots } from "@/features/accounts/remoteNode";
import { useDraftStore } from "@/shared/stores/draftStore";
import { clearPendingOAuth } from "./pendingOAuth";
import { safeLocal, safeSession } from "./safeStorage";

export function clearSessionDrafts() {
  useDraftStore().clearAllDrafts();
  resetNodeLabels();
  clearNodeSnapshots();
  clearPendingOAuth();
  safeSession.removeItem("nexus_v2_playground_session_api_key");
  safeSession.removeItem("nexus_v2_playground_manual_key");
  safeSession.removeItem("nexus_v2_cli_checked_revision");
  safeLocal.removeItem("nexus_v2_pending_cli_environment");
}
