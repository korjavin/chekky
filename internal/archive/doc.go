// Package archive backs up verified immutable capture bytes to private R2.
// It does not discover configuration, persist jobs, or remove local originals.
//
// R2 protocol contracts used by the adapter and its synthetic SDK HTTP tests
// (checked 2026-11-03; these are contract tests, not live R2 verification):
//
//   - https://developers.cloudflare.com/r2/api/s3/api/#implemented-object-level-operations
//     documents atomic PutObject conditional evaluation against committed state,
//     If-None-Match support, and concurrent create-only writes yielding 412.
//     It also lists Content-MD5 for PutObject: the preflight MD5 guards upload
//     bytes against changes between reads; only GET+SHA256 verifies the archive.
//   - https://docs.aws.amazon.com/AmazonS3/latest/API/API_PutObject.html
//     specifies If-None-Match: *, 412 for existing objects and 409 for a
//     conflicting write. Every attempt here sends the condition; no HEAD or
//     existence check authorizes an unconditional PUT.
//   - https://developers.cloudflare.com/r2/reference/consistency/
//     describes strong read-after-write consistency and negative reads during
//     in-flight writes. A failed/ambiguous PUT followed by GET can be reconciled
//     only by hashing complete matching bytes; NoSuchKey leaves it pending.
//   - https://developers.cloudflare.com/r2/examples/aws/aws-sdk-go/
//     uses AWS Go v2, explicit R2 credentials, region auto and the account S3
//     endpoint. This implementation constructs options directly, avoiding the
//     default configuration loader and its environment/credential discovery.
//   - https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-endpoints.html
//     documents BaseEndpoint and S3 virtual hosting. We force path style, pin
//     the final HTTPS account endpoint, disable proxies and refuse redirects.
//   - https://developers.cloudflare.com/r2/reference/data-location/
//     specifies the optional eu/fedramp/us jurisdiction label on S3 endpoints.
//   - https://developers.cloudflare.com/r2/api/error-codes/
//     specifies S3 XML error codes: HTTP400 ClientDisconnect/IncompleteBody
//     are retryable upload interruptions, whereas HTTP404 NoSuchBucket needs
//     configuration repair. NoSuchKey on verification leaves the job pending;
//     BadDigest means invalid upload bytes, InvalidDigest a malformed request.
//
// S3 v1.88.4 is pinned to retain this repository's Go 1.22 build contract:
// https://github.com/aws/aws-sdk-go-v2/blob/service/s3/v1.88.4/service/s3/go.mod
// Current SDK releases require Go 1.24; a toolchain upgrade is separate work.
// SigV4 and protocol serialization remain SDK code; SHA256 here verifies source
// and downloaded content, never ETags or user-defined metadata. Rollout must
// separately verify private bucket policy, real credentials and live R2 behavior.
package archive
