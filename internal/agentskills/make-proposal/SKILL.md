---
name: make-proposal
description: Turn a plan or decision into a reviewable Tandem HTML artifact. Use when asked to make a proposal, including /make-proposal, or to revise feedback on an existing proposal.
---

# Make a proposal

1. Read `tandem-artifacts.artifact_docs` before authoring. Use the `paper-explainer` guide when a stepped visual would help. Ground the proposal in the user's goals and the current system; distinguish agreed decisions, recommendations, and open questions. Don't implement the proposal unless asked.
2. Write a self-contained HTML file in the workspace. Lead with the decision and recommendation. Show the current flow and the proposed flow, alternatives with real tradeoffs, what changes for the user, risks, and what would validate the change. Use semantic headings and label figures so reviewers can refer to them by name.
3. Use HTML, CSS, and inline SVG to show things prose obscures: topology, sequences, state transitions, before/after comparisons, or an interactive example. Add JS only if interaction makes a decision easier to understand. For an animation, supply play/pause or step controls, respect reduced-motion preferences, and keep the explanation usable without motion or JS. In sandboxed sessions follow the static-document restrictions from `artifact_docs`; show steps side by side instead. Make the document work at narrow and wide sizes, with readable contrast and keyboard-accessible controls. Keep it self-contained and don't embed private data, call external services, or build a feedback form into the page.
4. Publish with `artifact_publish({path, title})` **from this session**, so review feedback reaches it. Tell the user to open the artifact and choose **Review**. They can add general comments or quote selected text, then **Send feedback** as one prompt. This is Tandem UI, not HTML you need to implement. Keep the publishing session open for review.
5. On feedback, use the artifact ID and revision in the prompt to read the reviewed version. Check the latest revision before editing; don't silently overwrite someone else's changes. Respond to the comments and publish a new revision of the same artifact with `artifactId` and `baseRevision`. Briefly say which decisions changed or still need the user's call.
