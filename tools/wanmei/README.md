# Perfect World CS2

Python 3.9+ queries public profiles and Valve matchmaking summaries without
login. A nickname must have a unique exact match on the first search page.
Use a 17-digit SteamID64 to disambiguate. Missing scores and empty responses
do not establish that a player has never played.

For recent Perfect World matches, set both `SOYO_WANMEI_TOKEN` and
`SOYO_WANMEI_STEAMID` locally for the same signed-in account. The latter
is the caller's SteamID64. Keep both outside the repository and chat.
Only the platform match request uses them. The tool requests data source 3
and displays up to five matches only when the API marks the list public.
