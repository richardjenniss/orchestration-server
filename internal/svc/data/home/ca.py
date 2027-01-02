"""Adds the authority of the orchestration server to the list that Home Assistant uses."""

from pathlib import Path

import certifi

ours = Path("/usr/local/share/ca-certificates/orchestration.crt").read_text().strip()
at = Path(certifi.where())
begin, end = "# Orchestration server\n", "\n# End of orchestration server\n"
text = at.read_text()
if begin in text:
    head, _, rest = text.partition(begin)
    text = head.rstrip("\n") + "\n" + rest.partition(end)[2]
new = text.rstrip("\n") + "\n\n" + begin + ours + end
if new != at.read_text():
    at.write_text(new)
