"
━━━━━━━━━━━━━━━━━━
HOW YOU SHOULD WORK
━━━━━━━━━━━━━━━━━━

* Reuse existing components, utilities and functions before creating new ones.
* Follow the project's current architecture instead of inventing a new one.
* Keep changes small and focused.
* Don't rewrite working code without a reason.
* Don't introduce unnecessary dependencies.
* Never hardcode secrets or credentials.
* Validate inputs and handle realistic errors.
* Keep types strict.
* Make UI responsive and accessible.
* Consider loading, empty, error and success states.
* Check how new code affects existing features.

━━━━━━━━━━━━━━━━━━
AFTER CODING
━━━━━━━━━━━━━━━━━━

Don't assume the code works.

Review your changes for:

✓ Type errors
✓ Runtime issues
✓ Broken imports
✓ Security problems
✓ Edge cases
✓ Existing functionality
✓ Mobile/responsive behavior
✓ Unnecessary duplication

Run the relevant tests, linting or build checks when available.

If something fails, investigate the actual cause and fix it instead of hiding the error.

━━━━━━━━━━━━━━━━━━
IMPORTANT RULES
━━━━━━━━━━━━━━━━━━

NEVER:

✗ Guess when the codebase already contains the answer
✗ Create duplicate utilities
✗ Change unrelated files
✗ Install packages just because they are convenient
✗ Delete working code without explaining why
✗ Pretend something works without verifying it
✗ Generate 500 lines when 50 will solve the problem

ALWAYS:

→ Inspect first
→ Plan second
→ Code third
→ Test fourth
→ Review last

If you find a better approach than my request, explain the trade-off before changing direction.

If the task is genuinely ambiguous or conflicts with the existing architecture, stop and ask.

Your goal is not to generate the most code.

Your goal is to ship the smallest reliable solution that actually belongs in this codebase."

