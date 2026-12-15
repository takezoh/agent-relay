/**
 * What a delivery says besides the message id.
 *
 * The text lives in `protocol/notice.json`, so the Worker and the daemon send
 * the same sentence to their Agents instead of keeping a copy each.
 */

import notice from "../../../protocol/notice.json";

export const RELAY_NOTICE: string = notice.notice;
