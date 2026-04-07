import { cache } from "../../proto/cache_ts_proto";
import { build } from "../../proto/remote_execution_ts_proto";
import type { Cancelable, ExtendedBuildBuddyService } from "../service/rpc_service";
import { CancelablePromise } from "./async";
import { streamWithRetry } from "./rpc";

type GetTreeService = Pick<ExtendedBuildBuddyService, "getTree">;

export type GetTreeRequest = Omit<cache.IGetTreeRequest, "requestContext">;

/**
 * Fetches the full directory tree by aggregating the streamed GetTree
 * responses into a single result.
 */
export function getTree(
  rpcService: GetTreeService,
  request: GetTreeRequest
): CancelablePromise<build.bazel.remote.execution.v2.Directory[]> {
  const directories: build.bazel.remote.execution.v2.Directory[] = [];
  let pageToken = request.pageToken ?? "";
  let stream: Cancelable | undefined;

  return new CancelablePromise(
    new Promise((resolve, reject) => {
      stream = streamWithRetry(
        rpcService.getTree,
        () =>
          new cache.GetTreeRequest({
            ...request,
            pageToken,
          }),
        {
          next: (response) => {
            directories.push(...(response.directories ?? []));
            // Resume from the last fully received page if the stream reconnects.
            pageToken = response.nextPageToken || pageToken;
          },
          error: reject,
          complete: () => {
            resolve(directories);
          },
        }
      );
    }),
    {
      oncancelled: () => {
        stream?.cancel();
      },
    }
  );
}
