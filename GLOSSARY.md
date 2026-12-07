# klaus-gateway channel delivery

These terms describe the gateway's channel lifecycle. A2A tasks and operations retain their [protocol meanings](https://a2a-protocol.org/latest/specification/); the delivery terms below are local gateway concepts.

## Language

**Turn**:
A person's request and the agent's response in a channel conversation. A turn can pause for input while its A2A task remains resumable.

**Turn delivery**:
The handling of a turn's output in its channel, including progress, answer text and input prompts. It is settled when no output remains to render or retry, including handoff to a persisted prompt.
_Avoid_: Task execution, task completion

**Delivery record**:
A turn's unacknowledged delivery, associating its conversation, A2A task and rendered progress. Its existence does not imply that the task is still working.
_Avoid_: In-flight task, running task

**Delivery acknowledgment**:
The channel adapter's confirmation that delivery has settled. It ends recovery for that delivery without changing the A2A task's state.
_Avoid_: Task completion

**Sender**:
The person identified by a stable channel user ID. Their display email is attribution; their authenticated identity comes from the token's claims.
_Avoid_: Subject for a channel user ID

**Account linking**:
The association of a Slack user with their sign-in identity. A linked account does not by itself grant permission to instruct an agent in another person's thread.
_Avoid_: Thread access, elicitation completion

**Thread access**:
Permission to instruct the agent in one thread, held by its initiator and the senders they approve. It is an application permission, separate from an OAuth authorization grant.
_Avoid_: OAuth grant, workspace access

**Session binding**:
The thread row's record of the kagent Session its turns run on, the A2A `contextId` of every message the thread sends (the row's `agent_instance_id`). Reconciling it asks the controller whether it still has that Session and clears the binding when it does not; the reply whose write clears it gets the starting-fresh notice.
_Avoid_: Resume, for the binding or its check: kagent's ResumeSession takes a SUSPENDED Session back to READY, and an A2A resume answers an interrupted task

**Parked message**:
A sender's message awaiting account linking, thread access, a workspace choice, or workspace access before it can run.
_Avoid_: Paused task, pending authorization

**Thread inbox**:
The messages queued for a thread's next available turn, including released parked messages. Being queued does not establish that the sender is authorized when the message runs.
_Avoid_: A2A task queue

**Account-link prompt**:
A request for one person to link their Slack account to their sign-in identity. Its presentation does not establish an account link or grant thread access.
_Avoid_: Authorization, elicitation completion

**Account-link notice**:
A thread's shared message naming the people awaiting account linking and those who have linked their accounts.
Its linked users describe completed account links, not current token validity or thread access. Prompt identities and delivery revisions are local presentation records, not OAuth grants, MCP elicitation identities or A2A task states.

**Slack message reference**:
The channel ID and message timestamp that together identify a Slack message.
_Avoid_: Anchor

**URL mode elicitation**:
An [MCP request](https://modelcontextprotocol.io/specification/2026-07-28/client/elicitation) for a person to act at a server-provided URL, such as signing in or approving a tool call. Accepting it expresses willingness to proceed; only the server determines whether the requested interaction succeeded.
_Avoid_: Sign-in for every URL elicitation, OAuth consent

**Elicitation prompt**:
A Slack presentation of a server's URL mode elicitation, with controls to open the URL, retry, or decline. Answering the prompt does not establish that the interaction at the URL succeeded.
_Avoid_: Connector consent, OAuth consent

**Elicitation continuation**:
The saved gateway action that a person's response to an elicitation prompt may attempt, such as retrying a call or resuming a task.
_Avoid_: Authorization grant, elicitation completion

**Elicitation return**:
The browser's return to the gateway from an elicitation page, allowing the gateway to attempt the prompt's continuation. It is an application signal, separate from an OAuth callback or an MCP completion notification.
