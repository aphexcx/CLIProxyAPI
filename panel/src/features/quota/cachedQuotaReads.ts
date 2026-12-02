import { authFilesApi } from '@/services/api/authFiles';
import { apiClient } from '@/services/api/client';
import {
  captureClaudeSeatReserveAnswers,
  publishClaudeSeatReserves,
  readClaudeSeatReserve,
} from '@/services/api/claudeSeatReserve';

export const QUOTA_CACHE_READ_INTERVAL_MS = 5_000;
const subscribers = new Set<symbol>();
let timer: ReturnType<typeof setTimeout> | undefined;
let reading = false;

function scheduleRead() {
  if (subscribers.size === 0 || timer !== undefined || reading) return;
  timer = setTimeout(async () => {
    timer = undefined;
    if (subscribers.size === 0) return;
    reading = true;
    try {
      // One cache-only list read seeds all visible seats using the existing
      // connection, file-generation and overlapping-response guards.
      const connection = apiClient.getConnectionRevision();
      const answers = captureClaudeSeatReserveAnswers();
      const data = await authFilesApi.list();
      // The same read carries each seat's reserve for the page's list. A Lift
      // or an End answered meanwhile is newer than this listing: keep it.
      if (
        connection === apiClient.getConnectionRevision() &&
        answers === captureClaudeSeatReserveAnswers()
      ) {
        publishClaudeSeatReserves(
          (data?.files ?? []).map((file) => ({
            name: file.name,
            quota_reserve: readClaudeSeatReserve(file.quota_reserve),
            credential_generation: file.credential_generation,
          }))
        );
      }
    } catch {
      // Retain the last snapshot; the next shared read can recover.
    } finally {
      reading = false;
      scheduleRead();
    }
  }, QUOTA_CACHE_READ_INTERVAL_MS);
}

/** A visible native-cache card joins one shared, delayed list reader. */
export function subscribeQuotaCacheReads(): () => void {
  const subscriber = Symbol();
  subscribers.add(subscriber);
  scheduleRead();
  return () => {
    subscribers.delete(subscriber);
    if (subscribers.size === 0 && timer !== undefined) {
      clearTimeout(timer);
      timer = undefined;
    }
  };
}
