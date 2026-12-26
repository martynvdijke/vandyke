import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';

import '../api/models.dart';
import '../providers.dart';
import '../utils.dart';
import 'common.dart';
import 'entry_detail_sheet.dart';

/// The day's picked slip, shown above the feed on the home ledger.
///
/// It follows the ledger's editorial grammar: an accent rule on the left, an
/// eyebrow, the misspelling struck through, the correction, the date, and a
/// chevron. Tapping anywhere opens the same dossier as a list card.
class SlipOfTheDayCard extends ConsumerWidget {
  const SlipOfTheDayCard({super.key, required this.slip});

  final DailySlip slip;

  @override
  Widget build(BuildContext context, WidgetRef ref) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final entry = slip.entry;
    final baseUrl = ref.watch(apiClientProvider).baseUrl;
    return Semantics(
      button: true,
      label:
          'Slip of the day: ${entry.word} should read ${entry.meaning}. '
          'Open entry ${entry.id}.',
      child: Material(
        color: scheme.surface,
        shape: RoundedRectangleBorder(
          borderRadius: BorderRadius.circular(18),
          side: BorderSide(color: scheme.outlineVariant),
        ),
        clipBehavior: Clip.antiAlias,
        child: InkWell(
          key: const ValueKey('slip-of-day'),
          onTap: () => showEntryDetailSheet(context, entry),
          child: Container(
            decoration: BoxDecoration(
              border: Border(
                left: BorderSide(color: scheme.secondary, width: 4),
              ),
            ),
            padding: const EdgeInsets.fromLTRB(16, 13, 10, 14),
            child: Row(
              crossAxisAlignment: CrossAxisAlignment.center,
              children: [
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Row(
                        children: [
                          Expanded(
                            child: Text(
                              'SLIP OF THE DAY',
                              maxLines: 1,
                              overflow: TextOverflow.ellipsis,
                              style: theme.textTheme.labelSmall?.copyWith(
                                letterSpacing: 1.7,
                                fontWeight: FontWeight.w700,
                                color: scheme.secondary,
                              ),
                            ),
                          ),
                          const SizedBox(width: 8),
                          Text(
                            formatFullLedgerDate(entry.createdAt),
                            style: theme.textTheme.labelSmall?.copyWith(
                              fontSize: 9.5,
                              letterSpacing: 0.6,
                              fontWeight: FontWeight.w600,
                              color: scheme.onSurfaceVariant,
                            ),
                          ),
                        ],
                      ),
                      const SizedBox(height: 7),
                      Text(
                        entry.word.isEmpty ? 'Photo entry' : entry.word,
                        maxLines: 1,
                        overflow: TextOverflow.ellipsis,
                        style: TextStyle(
                          fontFamily: 'Newsreader',
                          fontSize: 23,
                          height: 1.15,
                          letterSpacing: -0.4,
                          fontWeight: FontWeight.w500,
                          color: scheme.onSurface,
                          decoration: TextDecoration.lineThrough,
                          decorationColor: scheme.onSurfaceVariant.withValues(
                            alpha: .55,
                          ),
                          decorationThickness: 1.3,
                        ),
                      ),
                      const SizedBox(height: 4),
                      Row(
                        children: [
                          Icon(
                            Icons.arrow_right_alt,
                            size: 19,
                            color: scheme.secondary,
                          ),
                          const SizedBox(width: 5),
                          Expanded(
                            child: Text(
                              entry.meaning,
                              maxLines: 2,
                              overflow: TextOverflow.ellipsis,
                              style: theme.textTheme.bodyMedium?.copyWith(
                                fontSize: 13.5,
                                height: 1.35,
                              ),
                            ),
                          ),
                        ],
                      ),
                      if (entry.person.isNotEmpty) ...[
                        const SizedBox(height: 8),
                        PersonChip(person: entry.person, fontSize: 9.5),
                      ],
                    ],
                  ),
                ),
                if (entry.hasPhoto) ...[
                  const SizedBox(width: 10),
                  ClipRRect(
                    borderRadius: BorderRadius.circular(10),
                    child: SizedBox(
                      width: 56,
                      height: 56,
                      child: Image.network(
                        entry.photoFor(baseUrl),
                        fit: BoxFit.cover,
                        semanticLabel: 'Photo evidence for ${entry.word}',
                        errorBuilder: (_, _, _) =>
                            _SlipPhotoFallback(scheme: scheme),
                        loadingBuilder: (context, child, progress) {
                          if (progress == null) return child;
                          return _SlipPhotoFallback(scheme: scheme);
                        },
                      ),
                    ),
                  ),
                ],
                const SizedBox(width: 2),
                Icon(
                  Icons.chevron_right,
                  size: 20,
                  color: scheme.onSurfaceVariant.withValues(alpha: .7),
                ),
              ],
            ),
          ),
        ),
      ),
    );
  }
}

class _SlipPhotoFallback extends StatelessWidget {
  const _SlipPhotoFallback({required this.scheme});

  final ColorScheme scheme;

  @override
  Widget build(BuildContext context) {
    return Container(
      color: scheme.surfaceContainerHigh,
      alignment: Alignment.center,
      child: Icon(
        Icons.image_not_supported_outlined,
        size: 20,
        color: scheme.onSurfaceVariant,
      ),
    );
  }
}

/// A quiet placeholder reserving the card's height while `/slip` is in flight,
/// so the feed below does not jump when the pick arrives.
class SlipOfTheDayPlaceholder extends StatelessWidget {
  const SlipOfTheDayPlaceholder({super.key});

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    return Container(
      key: const ValueKey('slip-of-day-placeholder'),
      padding: const EdgeInsets.fromLTRB(16, 15, 16, 16),
      decoration: BoxDecoration(
        color: scheme.surface,
        borderRadius: BorderRadius.circular(18),
        border: Border.all(color: scheme.outlineVariant),
      ),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        mainAxisSize: MainAxisSize.min,
        children: [
          _SkeletonLine(width: 118, height: 9, color: scheme),
          const SizedBox(height: 12),
          _SkeletonLine(width: 190, height: 18, color: scheme),
          const SizedBox(height: 9),
          _SkeletonLine(width: 232, height: 12, color: scheme),
        ],
      ),
    );
  }
}

class _SkeletonLine extends StatelessWidget {
  const _SkeletonLine({
    required this.width,
    required this.height,
    required this.color,
  });

  final double width;
  final double height;
  final ColorScheme color;

  @override
  Widget build(BuildContext context) {
    return Container(
      width: width,
      height: height,
      decoration: BoxDecoration(
        color: color.onSurface.withValues(alpha: .07),
        borderRadius: BorderRadius.circular(999),
      ),
    );
  }
}
