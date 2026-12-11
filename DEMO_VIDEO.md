# PaySplit demo video

**Watch (5 min):** [https://drive.google.com/file/d/1I9EIesno-ii_Bm5wBdsZd91xy-HqGM1X/view?usp=drive_link](https://drive.google.com/file/d/1I9EIesno-ii_Bm5wBdsZd91xy-HqGM1X/view?usp=drive_link)

What it shows, against the live sandbox deployment:

1. A verified user with a Monnify salary account, masked beneficiary and priority rules
2. A ₦500,000 salary arriving by signed webhook and being split into a wallet and a bank transfer
3. A replayed webhook doing nothing, a forged signature refused, and a request without a session refused
4. A transaction receipt and a CSV statement whose totals match its rows
5. The tests, CI and design decisions behind it (`docs/DESIGN_DECISIONS.md`)

Live API: https://paysplit-api-8xpt.onrender.com (free tier, so the first request after idle can take about 30 seconds)
