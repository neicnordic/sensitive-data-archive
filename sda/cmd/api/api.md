# API

The API service provides data submitters with functionality to control
their submissions. Users are authenticated with a JWT.

## Service Description

Endpoints:

- `/files`
  1. Parses and validates the JWT token against the public keys, either locally provisioned or from OIDC JWK endpoints, and checks that its `aud` claim contains one of the accepted audiences.
  2. The `sub` field from the token is extracted and used as the user's identifier
  3. All files belonging to this user are extracted from the database, together with their latest status and creation date

    Example:

    ```bash
    $ curl 'https://server/files' -H "Authorization: Bearer $token"
  [{"inboxPath":"requester_demo.org/data/file1.c4gh","fileStatus":"uploaded","createAt":"2023-11-13T10:12:43.144242Z"}] 
  ```

    It is possible to limit the returned results by supplying a base path prefix in the query. In this case only files that have a path that starts with `submission-1` will be returned.

    The endpoint also supports keyset pagination using a `cursor` query parameter and an optional `limit`.

    - `limit` (optional): maximum number of items per page. If omitted, the API defaults to `1000`. The value must be a positive integer, cannot exceed `10000`, and non-positive values such as `0` are rejected with `400 Bad Request`.
    - `cursor` (optional): opaque cursor returned from a previous page. To fetch the first page omit this parameter.

    The response will include an `X-Next-Cursor` header when there are more pages available. The cursor is opaque (base64-encoded) and should be passed unchanged to the next request. To fetch all matching files, request the first page and continue making follow-up requests with the returned cursor until no `X-Next-Cursor` header is present.

    Example (first page, limit 100):

    ```bash
    curl -H "Authorization: Bearer $token" -X GET "https://HOSTNAME/files?path_prefix=submission-1&limit=100"
    ```

    Example (follow-up page using `X-Next-Cursor`):

    ```bash
    curl -H "Authorization: Bearer $token" -X GET "https://HOSTNAME/files?path_prefix=submission-1&limit=100&cursor=$cursor"
    ```

  If the `token` is invalid, 401 is returned.

- `/datasets`
  - accepts `GET` requests
  - Returns all datasets, along with their status and last modified timestamp, for which the user has submitted data.

  - Error codes
    - `200` Query execute ok.
    - `400` Error due to bad payload.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB failures.

    Example:

    ```bash
    $curl -H "Authorization: Bearer $token" -X GET  https://HOSTNAME/datasets
    [{"DatasetID":"EGAD74900000101","Status":"deprecated","Timestamp":"2024-11-05T11:31:16.81475Z"}]
    ```

### Admin endpoints

Admin endpoints are only available to a set of whitelisted users specified in the application config.

- `/file/ingest`
  - accepts `POST` requests with either:
    - A JSON payload: `{"filepath": "</PATH/TO/FILE/IN/INBOX>", "user": "<USERNAME>"}`
    - OR a `fileid` query parameter: `/file/ingest?fileid=<FILE_UUID>`
  - triggers the ingestion of the file.

  - If both a JSON payload and a `fileid` query parameter are provided in the same request, a `400 Bad Request` is returned.

  - Error codes
    - `200` Query executed successfully.
    - `400` Bad request (e.g. wrong `user` + `filepath` combination, both payload and fileid provided, invalid fileid, or invalid JSON).
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB or MQ failures.

    Example (JSON payload):

    ```bash
    curl -H "Authorization: Bearer $token" -H "Content-Type: application/json" -X POST -d '{"filepath": "/uploads/file.c4gh", "user": "testuser"}' https://HOSTNAME/file/ingest
    ```

    Example (fileid query parameter):

    ```bash
    curl -H "Authorization: Bearer $token" -X POST "https://HOSTNAME/file/ingest?fileid=<FILE_UUID>"

- `/file/cancel`
  - accepts `POST` requests with either:
    - A JSON payload: `{"filepath": "</PATH/TO/FILE/IN/INBOX>", "user": "<USERNAME>"}`
    - OR a `fileid` query parameter: `/file/cancel?fileid=<FILE_UUID>`
  - triggers the cancellation of the file, thus removing it from the archive and marking it as `disabled`. Only files that have not yet been linked to a dataset can be cancelled. If the file is already added to the archive it will be removed.

  - If both a JSON payload and a `fileid` query parameter are provided in the same request, a `400 Bad Request` is returned.

  - Error codes
    - `200` Query executed successfully.
    - `400` Bad request (e.g. wrong `user` + `filepath` combination, both payload and fileid provided, invalid fileid, or invalid JSON).
    - `401` Token user is not in the list of admins.
    - `404` File id is not found, file is not in archive, or file is already disabled.
    - `409` File has already been linked to a dataset.
    - `500` Internal error due to DB or MQ failures.

    Example (JSON payload):

    ```bash
    curl -H "Authorization: Bearer $token" -H "Content-Type: application/json" -X POST -d '{"filepath": "/uploads/file.c4gh", "user": "testuser"}' https://HOSTNAME/file/cancel
    ```

    Example (fileid query parameter):

    ```bash
    curl -H "Authorization: Bearer $token" -X POST "https://HOSTNAME/file/cancel?fileid=<FILE_UUID>"
    ```

- `/file/accession`
  - accepts `POST` requests with either:
    - A JSON payload: `{"accession_id": "<FILE_ACCESSION>", "filepath": "</PATH/TO/FILE/IN/INBOX>", "user": "<USERNAME>"}`
    - OR query parameters: `/file/accession?fileid=<FILE_UUID>&accessionid=<ACCESSION_ID>`
  - assigns accession ID to the file.

  - If both a JSON payload and query parameters are provided in the same request, a `400 Bad Request` is returned.

  - Error codes
    - `200` Query executed successfully.
    - `400` Bad request (e.g. wrong `user` + `filepath` combination, both payload and parameters provided, invalid fileid, or invalid JSON).
    - `401` Token user is not in the list of admins.
    - `404` Decrypted checksum not found.
    - `500` Internal error due to DB or MQ failures.

    Example (JSON payload):

    ```bash
    curl -H "Authorization: Bearer $token" -H "Content-Type: application/json" -X POST -d '{"accession_id": "my-id-01", "filepath": "/uploads/file.c4gh", "user": "testuser"}' https://HOSTNAME/file/accession
    ```

    Example (query parameters):

    ```bash
    curl -H "Authorization: Bearer $token" -X POST "https://HOSTNAME/file/accession?fileid=<FILE_UUID>&accessionid=<ACCESSION_ID>"
    ```

- `/file/verify/:accession`
  - accepts `PUT` requests with an accession ID as the last element in the query
  - triggers re-verification of the file with the specific accession ID.

  - Error codes
    - `200` Query execute ok.
    - `404` Error due to non existing accession ID.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB or MQ failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -H "Content-Type: application/json" -X PUT -d '{"accession_id": "my-id-01", "filepath": "/uploads/file.c4gh", "user": "testuser"}' https://HOSTNAME/file/accession
    ```

- `/file/:username/:fileid`
  - accepts `DELETE` requests
  - marks the file as `removed` in the database, and deletes it from the inbox.
  - The file is identified by its id, returned by `users/:username/:files`

  - Response codes
    - `200` Query execute ok.
    - `400` File id not provided
    - `401` Token user is not in the list of admins.
    - `404` File not found
    - `500` Internal error due to Inbox, DB or MQ failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -X DELETE https://HOSTNAME/file/user@demo.org/123abc
    ```

- `/dataset/create`
  - accepts `POST` requests with JSON data with the format: `{"accession_ids": ["<FILE_ACCESSION_01>", "<FILE_ACCESSION_02>"], "dataset_id": "<DATASET_01>"}`
  - creates a dataset from the list of accession IDs and the dataset ID.

- Error codes
  - `200` Query execute ok.
  - `400` Error due to bad payload.
  - `401` Token user is not in the list of admins.
  - `500` Internal error due to DB or MQ failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -H "Content-Type: application/json" -X POST -d '{"accession_ids": ["my-id-01", "my-id-02"], "dataset_id": "my-dataset-01"}' https://HOSTNAME/dataset/create
    ```

- `/dataset/release/*dataset`
  - accepts `POST` requests with the dataset name as last part of the path`
  - releases a dataset so that it can be downloaded.

  - Error codes
    - `200` Query execute ok.
    - `400` Error due to bad payload.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB or MQ failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -X POST  https://HOSTNAME/dataset/release/my-dataset-01
    ```
 
- `/dataset/*dataset`
  - accepts `GET` requests with the dataset accession id as part of the path
  - Get the state of a dataset

  - Error codes
    - `200` Query execute ok.
    - `400` Error due to bad payload.
    - `401` Token user is not in the list of admins.
    - `404` Dataset not found
    - `500` Internal error due to DB failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" https://HOSTNAME/dataset/my-dataset-01
    ```

- `/dataset/*dataset/files`
  - accepts `GET` requests with the dataset accession id as part of the path
  - List the files in a dataset.
    The results are not guaranteed to be consistent across pages if files
    are added to or removed from the dataset during pagination.
    Files are ordered by the order they were added to the dataset.

  - Error codes
    - `200` Query execute ok.
    - `400` Error due to bad payload.
    - `401` Token user is not in the list of admins.
    - `404` Dataset not found
    - `500` Internal error due to DB failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" https://HOSTNAME/dataset/my-dataset-01/files
    ```

- `/dataset/*dataset/files/{accessionID}`
  - accepts `DELETE` requests with the dataset accession id and a file accession id as parts of the path`
  - Requests to remove the association between the file and the dataset.
    The file itself is not deleted and must be deleted / disabled independently of the dataset if desired.
    A successful response indicates that the request has been queued,
    it does not mean the file has already been removed from the dataset.
    After a file removal the dataset should be released again to indicate that the desired modifications are complete
    and dataset should be available for download, etc again.

  - Error codes
    - `202` Removal request accepted and queued for processing
    - `400` Error due to bad payload.
    - `401` Token user is not in the list of admins.
    - `404` Dataset not found or file is not associated with the dataset
    - `500` Internal error due to DB or MQ failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -X DELETE  https://HOSTNAME/dataset/my-dataset-01/files/aa-file-123
    ```

- `/dataset/verify/*dataset`
  - accepts `PUT` requests with the dataset name as last part of the path`
  - triggers reverification of all files in the dataset.

  - Error codes
    - `200` Query execute ok.
    - `404` Error wrong dataset name.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB or MQ failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -X PUT  https://HOSTNAME/dataset/verify/my-dataset-01
    ```

- `/dataset/rotatekey/:dataset`
  - accepts `POST` requests with the dataset name as parameter
  - Triggers key rotation for all files in the dataset by sending a message to the rotatekey queue for each file.

  - Error codes
    - `200` Key rotation triggered successfully.
    - `400` Dataset ID not provided.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB or MQ failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -X POST  https://HOSTNAME/dataset/rotatekey/my-dataset-01
    ```

- `/file/rotatekey/:fileid`
  - accepts `POST` requests with the file ID as parameter
  - Triggers key rotation for the specified file by sending a message to the rotatekey queue.

  - Error codes
    - `200` Query execute ok.
    - `400` File ID not provided or message validation failed.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to MQ or DB failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -X POST  https://HOSTNAME/file/rotatekey/c2acecc6-f208-441c-877a-2670e4cbb040
    ```

- `/datasets/list`
  - accepts `GET` requests
  - Returns all datasets together with their status and last modified timestamp.

  - Error codes
    - `200` Query execute ok.
    - `400` Error due to bad payload.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB failures.

    Example:

    ```bash
    $curl -H "Authorization: Bearer $token" -X GET  https://HOSTNAME/datasets/list
    [{"DatasetID":"EGAD74900000101","Status":"deprecated","Timestamp":"2024-11-05T11:31:16.81475Z"},{"DatasetID":"SYNC-001-12345","Status":"registered","Timestamp":"2024-11-05T11:31:16.965226Z"}]
    ```

- `/datasets/list/:username`
  - accepts `GET` requests with the username name as last part of the path`
  - Returns all datasets, along with their status and last modified timestamp,for which the user has submitted data.

  - Error codes
    - `200` Query execute ok.
    - `400` Error due to bad payload.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -X GET  https://HOSTNAME/datasets/list/submission-user
    [{"DatasetID":"EGAD74900000101","Status":"deprecated","Timestamp":"2024-11-05T11:31:16.81475Z"}]
    ```

- `/users`
  - accepts `GET` requests
  - Returns all users with active uploads as a JSON array

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -X GET  https://HOSTNAME/users
    ```

  - Error codes
    - `200` Query execute ok.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB failure.

- `/users/:username/files`
  - accepts `GET` requests
  - Returns files (that are not part of a dataset) for a user with active uploads as a JSON array, paginated using a keyset cursor.

    Example (first page):

    ```bash
    curl -H "Authorization: Bearer $token" -X GET  https://HOSTNAME/users/submitter@example.org/files
    ```

    The endpoint supports the same pagination as `/files`:

    - `limit` (optional): maximum number of items to return.
    - `cursor` (optional): an opaque cursor returned in `X-Next-Cursor` from a previous page.

    Example (page with limit):

    ```bash
    curl -H "Authorization: Bearer $token" -X GET "https://HOSTNAME/users/submitter@example.org/files?path_prefix=submission-1&limit=50"
    ```

    Example (follow-up page):

    ```bash
    curl -H "Authorization: Bearer $token" -X GET "https://HOSTNAME/users/submitter@example.org/files?path_prefix=submission-1&limit=50&cursor=$cursor"
    ```

  - Error codes
    - `200` Query execute ok.
    - `401` Token user is not in the list of admins.
    - `500` Internal error due to DB failure.

- `/users/:username/file/:fileid`
  - accepts `GET` requests.
  - downloads a file from the inbox, re-encrypted with the client’s public key provided in the request header.
  - the public key provided in the header should be `base64` encoded.

  - Error codes
    - `200` Query execute ok.
    - `400` Client public key not provided or not valid.
    - `401` Token user is not in the list of admins.
    - `404` File not found
    - `500` Internal error due to Inbox, Reencrypt, DB, MQ or streaming failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -H "C4GH-Public-Key: $base64_encoded_public_key" -X GET  https://HOSTNAME/users/submitter@example.org/file/c2acecc6-f208-441c-877a-2670e4cbb040
    ```

- `/c4gh-keys/add`
  - accepts `POST` requests with the hex hash of the key and its description
  - registers the key hash in the database.

  - Error codes
    - `200` Query execute ok.
    - `400` Error due to bad payload.
    - `401` Token user is not in the list of admins.
    - `409` Key hash already exists in the database.
    - `500` Internal error due to DB failures.

    Example:

    ```bash
    curl -H "Authorization: Bearer $token" -H "Content-Type: application/json" -X POST -d '{"pubkey": "'"$( base64 -w0 /PATH/TO/c4gh.pub)"'", "description": "this is the key description"}' https://HOSTNAME/c4gh-keys/add
    ```

#### Configure RBAC

RBAC is configured according to the JSON schema below.
The path to the JSON file containing the RBAC policies needs to be passed through the `api.rbacFile` config definition.

The `policy` section will configure access to the defined endpoints. Unless specific rules are set, an endpoint will not be accessible.

- `action`: can be single string value i.e. `GET` or a regex string with `|` as separator i.e. `(GET)|(POST)|(PUT)`. In the latter case all actions in the list are allowed.
- `path`: the endpoint. Should be a string value with two different wildcard notations: `*`, matches any value and `:` that matches a specific named value
- `role`: the role that will be able to access the path, `"*"` will match any role or user.

The `roles` section defines the available roles

- `role`: rolename or username from the access token
- `roleBinding`: maps a user/role to another role, this makes roles work as groups which simplifies the policy definitions.

```json
{
   "policy": [
      {
         "role": "admin",
         "path": "/c4gh-keys/*",
         "action": "(GET)|(POST)|(PUT)"
      },
      {
         "role": "submission",
         "path": "/file/ingest",
         "action": "POST"
      },
      {
         "role": "admin",
         "path": "/file/cancel",
         "action": "POST"
      },
      {
         "role": "submission",
         "path": "/file/accession",
         "action": "POST"
      },
      {
         "role": "submission",
         "path": "/users",
         "action": "GET"
      },
      {
         "role": "submission",
         "path": "/users/:username/files",
         "action": "GET"
      },
      {
         "role": "*",
         "path": "/files",
         "action": "GET"
      }
   ],
   "roles": [
      {
         "role": "admin",
         "rolebinding": "submission"
      },
      {
         "role": "dummy@example.org",
         "rolebinding": "admin"
      },
      {
         "role": "test@example.org",
         "rolebinding": "submission"
      }
   ]
}
```

## Authentication settings
Tokens are only accepted when their `aud` claim contains at least one of the configured audiences, normally the client ID of the OIDC client that users log in with:

- `AUTH_ALLOWED_AUDIENCES` (`auth.allowed_audiences`): comma-separated list of accepted JWT audiences (required)

## Storage settings
The API service requires access to the "inbox" storage. To configure that, the following configuration is required:
```yaml
storage:
  inbox:
    ${STORAGE_IMPLEMENTATION}:
```
For more details on available configuration see [storage/v2 README.md](../../internal/storage/v2/README.md)

## Audit log
Every request to an endpoint behind authentication writes one audit event to stdout, whatever the log level, including requests that fail authentication or authorization. The event is a JSON object on its own line, with the same schema as the download service, and can be told apart from the application log by `"type":"audit"`:

```json
{"type":"audit","event":"api.request","timestamp":"2026-10-16T12:34:56.789Z","userId":"user@example.org","fileId":"3a7f2c91-b4e0-4d8a-9f3b-2c6e1a0d5f8e","correlationId":"4bf92f3577b34da6a3ce929d0e0e4736","path":"/file/ingest","httpStatus":200,"method":"POST","filePath":"inbox/file.c4gh","submissionUser":"submitter@example.org"}
```

- `type`: always `audit`.
- `event`: always `api.request`.
- `timestamp`: when the request finished, in UTC.
- `userId`: the subject of the token, empty when authentication failed.
- `correlationId`: the trace id of the request, the same value as `trace-id` in the application log.
- `path`: the request path, without the query string, which can carry an access token.
- `fileId`: the file the request acts on: the file id in the path, or for `POST /file/ingest`, `POST /file/cancel` and `POST /file/accession` the `fileid` query parameter or the file the body names. No other query parameter is read.
- `httpStatus`: the status code returned to the client.
- `method`: the HTTP method.
- `filePath` and `submissionUser`: set by `POST /file/ingest` and `POST /file/cancel`.
- `filePath` and `accessionId`: set by `POST /file/accession`.
- `datasetId`: the dataset the request acts on: the dataset id in the path, or for `POST /dataset/create` the dataset the body names.

The event never contains the token, the `Authorization` header or other request body content. Audit logging cannot be turned off. If the write to stdout fails, the whole event is written to the application log at error level instead, so the record is not lost.

## Observability
The API service initializes the observability package, for configuration options and additional details see
[Observability README.md](../../pkg/observability/README.md).