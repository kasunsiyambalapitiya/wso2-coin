# Rewards

Employees claim O2C coins for activities they have done: certifications, hackathons, mentoring and more.
Each claim carries evidence and goes to an approver. An employee sends, tracks and withdraws a claim; an
approver approves or rejects it, and an approved claim is paid from Rewards' treasury wallet.

- [backend/](backend/): the Go API (Gin, MySQL, Choreo).
- The UI is a feature of One WSO2 (`one-wso2/webapp/src/features/rewards`).
- Wallets come from this repo's [transaction-service](../../operations/transaction-service/).
