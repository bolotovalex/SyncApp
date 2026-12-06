# M1 identity API

The JSON endpoints under `/api/v1` use HTTPS. Credentials, invitation codes, recovery codes, and session tokens are submitted in headers or JSON bodies. Responses containing secrets are marked no-store. Administrative endpoints require an administrator bearer token.

| Method and path | Request or behavior |
| --- | --- |
| POST /api/v1/auth/invitations | Administrator creates a single-use invitation for `username`. The response contains its secret. |
| POST /api/v1/auth/register | Consume an `invitation` and set a `password`. |
| POST /api/v1/auth/login | Exchange `username`, `password`, optional `device`, and, when enabled, `code` for a revocable bearer token and device session ID. |
| GET /api/v1/auth/me | Return the authenticated account and its quota. |
| DELETE /api/v1/auth/session | Revoke the current bearer token. |
| GET /api/v1/auth/devices | List the caller's active device sessions. |
| DELETE /api/v1/auth/devices/{device} | Revoke a session belonging to the caller. |
| POST /api/v1/auth/totp/setup | Return a Base32 seed for a pending setup. Configure the authenticator for six digits, SHA-1 and a 30-second period. |
| POST /api/v1/auth/totp | Confirm setup with `code`, revoke other sessions, and return single-use recovery codes. |
| POST /api/v1/groups | Administrator creates a group from `name`. |
| PUT or DELETE /api/v1/groups/{group}/members/{user} | Administrator adds or removes a group member. |
| PUT /api/v1/grants/{resource} | Administrator updates a grant for one `user_id` or `group_id`. Permission values are 0 to remove, 1 to read, 2 to write, and 3 to manage. |
| GET /api/v1/grants/{resource} | Return the caller's highest applicable direct or group grant, or 403 if no grant applies. |
| PUT /api/v1/users/{user}/quota | Administrator sets `quota_bytes`. Use null to clear the limit. |
| GET /api/v1/audit | Administrator reads the 100 most recent security mutation events. |

Invitations expire after 24 hours and bearer tokens expire after 30 days. Both are stored as digests. Tokens and recovery codes are shown when issued. Keep them out of URLs and logs. A TOTP time step or recovery code can be used once.

The offline first-admin command is unchanged. The dashboard accepts administrator Basic credentials while TOTP is disabled. After TOTP enrollment, use an administrator bearer token obtained from the login endpoint. The interactive web login is part of the web client.

Resource IDs identify future storage objects. Actual file access and quota enforcement at publication require M2 storage operations.
