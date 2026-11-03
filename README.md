# chekky

A Telegram bot that collects your family's shopping receipts.

Everyone in the family drops receipt photos into one private Telegram group.
chekky keeps every original, reads what was bought, and builds a record of
where the money goes, without anyone typing numbers into a spreadsheet.

## Who it's for

A family (or any small household) that wants to know what it spends on
groceries, household, personal care and the rest, but won't keep a budget app
up to date by hand.

## How it will work

1. Create a private Telegram group just for receipts and add the bot.
2. Anyone in the group sends a photo of a receipt, as a normal photo. Albums
   work; each photo counts as its own receipt.
3. The bot replies briefly: how many items it found, the total, and the most
   likely category. If it can't read the photo, it asks you to resend it.

That's it. No commands, no forms, no app to install.

## What happens to your receipts

- **The original is kept.** Every photo is stored exactly as Telegram
  delivered it, together with who sent it and when. Readings can be redone
  later with better models; the originals are the source of truth.
- **Private by design.** The bot only listens to groups it was set up for and
  ignores everything else. Receipts are stored on the owner's own server, and
  the original photos also get a private off-site copy. The readings and
  sender details are not backed up off-site yet. Nothing is public.
- **Readings are approximate.** An AI model reads the merchant, date, total,
  currency and line items. It is good, not perfect: numbers are checked and
  improved over time on real receipts.

## Status

**Not live yet.** The first version is being rolled out now: capturing and
reading photo receipts in one family group. The replies and off-site backup
described above are how that first version is meant to work once it's live.

Planned next:
- PDF and file receipts
- Re-reading the whole month's receipts with improved models

## For developers

Engineering notes: [docs/technical.md](docs/technical.md).
Deployment: [docs/deployment.md](docs/deployment.md).
