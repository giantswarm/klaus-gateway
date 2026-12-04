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
