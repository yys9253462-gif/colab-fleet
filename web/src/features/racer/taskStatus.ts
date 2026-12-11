export function isActiveRacerTask(task?: { status: string }): boolean {
  return task?.status === "running" || task?.status === "pending" || task?.status === "queued";
}
