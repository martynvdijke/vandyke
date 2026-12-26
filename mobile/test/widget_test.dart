import 'dart:async';
import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';
import 'package:vandyke/src/api/api_client.dart';
import 'package:vandyke/src/api/models.dart';
import 'package:vandyke/src/config.dart';
import 'package:vandyke/src/providers.dart';
import 'package:vandyke/src/screens/ledger_screen.dart';
import 'package:vandyke/src/screens/setup_screen.dart';
import 'package:vandyke/src/screens/stats_screen.dart';
import 'package:vandyke/src/storage.dart';
import 'package:vandyke/src/theme/tokens.dart';
import 'package:vandyke/src/theme/vandyke_theme.dart';
import 'package:vandyke/src/widgets/common.dart';
import 'package:vandyke/src/widgets/person_filter_bar.dart';
import 'package:vandyke/src/widgets/recent_entries_strip.dart';

void main() {
  test('the theme carries the editorial palette', () {
    final theme = VandykeTheme.light();
    expect(theme.colorScheme.primary, VandykeColors.green);
    expect(theme.scaffoldBackgroundColor, VandykeColors.parchment);
    expect(theme.textTheme.displaySmall?.fontFamily, 'Newsreader');
    expect(theme.textTheme.bodyMedium?.fontFamily, 'DMSans');
  });

  test('the default server is used until one is saved', () {
    expect(defaultServerUrl, 'https://vandyke.thor.edu');
    expect(resolveInitialServerUrl(null), defaultServerUrl);
    expect(resolveInitialServerUrl('  '), defaultServerUrl);
    expect(
      resolveInitialServerUrl('https://ledger.example.com'),
      'https://ledger.example.com',
    );
  });

  testWidgets('setup prefills the default ledger address', (tester) async {
    final container = ProviderContainer(
      overrides: [appStorageProvider.overrideWithValue(_FakeStorage())],
    );
    addTearDown(container.dispose);

    await tester.pumpWidget(
      UncontrolledProviderScope(
        container: container,
        child: MaterialApp(
          theme: VandykeTheme.light(),
          home: const SetupScreen(),
        ),
      ),
    );
    await tester.pumpAndSettle();

    final field = tester.widget<TextField>(find.byType(TextField).first);
    expect(field.controller?.text, defaultServerUrl);
    expect(find.text('Open the ledger'), findsOneWidget);
  });

  testWidgets('ledger renders entries, stats, and the latest slips strip', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger();
    final container = await _pumpLedger(tester, ledger);

    expect(find.text('LATEST SLIPS'), findsOneWidget);
    expect(find.byType(RecentEntriesStrip), findsOneWidget);
    // The sort chip is the only place the order is named.
    expect(find.text('Newest first'), findsOneWidget);
    // Each of the newest two appears in both the strip and its card.
    expect(find.text('Van Dyke'), findsNWidgets(2));
    expect(find.text('Vandike'), findsNWidgets(2));
    expect(find.text('2 entries on file'), findsOneWidget);
    expect(container.read(ledgerProvider).items.length, 2);
  });

  testWidgets('slip of the day card opens the entry dossier', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger(slipPayload: _slipPayload());
    await _pumpLedger(tester, ledger);

    expect(find.text('SLIP OF THE DAY'), findsOneWidget);
    expect(find.text('Slipword'), findsOneWidget);
    expect(find.text('Slipwright'), findsOneWidget);
    expect(ledger.requests.any((uri) => uri.path.endsWith('/slip')), isTrue);

    await tester.tap(find.byKey(const ValueKey('slip-of-day')));
    await tester.pumpAndSettle();

    expect(find.text('LEDGER ENTRY · NO. 50'), findsOneWidget);
    expect(find.textContaining('Mar 2026'), findsWidgets);
    expect(find.text('Reception'), findsWidgets);
  });

  testWidgets(
    'slip of the day hides while a search or person filter is active',
    (tester) async {
      _useTallView(tester);
      final ledger = _FakeLedger(slipPayload: _slipPayload());
      await _pumpLedger(tester, ledger);
      expect(find.byKey(const ValueKey('slip-of-day')), findsOneWidget);

      await tester.enterText(find.byType(TextField), 'dyke');
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('slip-of-day')), findsNothing);

      await tester.tap(find.byTooltip('Clear search'));
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('slip-of-day')), findsOneWidget);

      await tester.tap(
        find.descendant(
          of: find.byType(PersonFilterBar),
          matching: find.text('Reception'),
        ),
      );
      await tester.pumpAndSettle();
      expect(find.byKey(const ValueKey('slip-of-day')), findsNothing);
    },
  );

  testWidgets('a 404 slip hides the card without a trace', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger();
    await _pumpLedger(tester, ledger);

    expect(find.byKey(const ValueKey('slip-of-day')), findsNothing);
    expect(find.byKey(const ValueKey('slip-of-day-placeholder')), findsNothing);
    expect(find.text('SLIP OF THE DAY'), findsNothing);
  });

  testWidgets('the slip placeholder holds its place while loading', (
    tester,
  ) async {
    _useTallView(tester);
    final gate = Completer<void>();
    final ledger = _FakeLedger(slipPayload: _slipPayload(), slipGate: gate);
    await _pumpLedger(tester, ledger, settle: false);
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 10));

    expect(
      find.byKey(const ValueKey('slip-of-day-placeholder')),
      findsOneWidget,
    );
    expect(find.text('SLIP OF THE DAY'), findsNothing);

    gate.complete();
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('slip-of-day')), findsOneWidget);
    expect(find.byKey(const ValueKey('slip-of-day-placeholder')), findsNothing);
  });

  testWidgets('slip errors hide quietly and pull-to-refresh retries', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger(slipErrorStatus: 500);
    await _pumpLedger(tester, ledger);
    expect(find.byKey(const ValueKey('slip-of-day')), findsNothing);
    expect(find.byKey(const ValueKey('slip-of-day-placeholder')), findsNothing);

    ledger.slipErrorStatus = null;
    ledger.slipPayload = _slipPayload();
    await tester.fling(find.byType(ListView), const Offset(0, 420), 1200);
    await tester.pumpAndSettle();
    expect(find.byKey(const ValueKey('slip-of-day')), findsOneWidget);
  });

  testWidgets('the shuffle button opens a random slip', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger(randomPayload: _randomPayload());
    await _pumpLedger(tester, ledger);

    expect(find.byTooltip('Open a random slip'), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('random-slip')));
    await tester.pumpAndSettle();

    expect(find.text('LEDGER ENTRY · NO. 60'), findsOneWidget);
    expect(find.text('Randy'), findsOneWidget);
    expect(ledger.randomRequests, 1);
  });

  testWidgets('the shuffle button ignores taps while a draw is in flight', (
    tester,
  ) async {
    _useTallView(tester);
    final gate = Completer<void>();
    final ledger = _FakeLedger(
      randomPayload: _randomPayload(),
      randomGate: gate,
    );
    await _pumpLedger(tester, ledger);

    await tester.tap(find.byKey(const ValueKey('random-slip')));
    await tester.pump();
    expect(ledger.randomRequests, 1);

    await tester.tap(
      find.byKey(const ValueKey('random-slip')),
      warnIfMissed: false,
    );
    await tester.pump();
    expect(ledger.randomRequests, 1);

    gate.complete();
    await tester.pumpAndSettle();
    expect(find.text('LEDGER ENTRY · NO. 60'), findsOneWidget);
  });

  testWidgets('a failed shuffle offers a retry that succeeds', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger(randomErrorStatus: 500);
    await _pumpLedger(tester, ledger);

    await tester.tap(find.byKey(const ValueKey('random-slip')));
    await tester.pumpAndSettle();
    expect(find.textContaining('Could not draw a random slip'), findsOneWidget);
    expect(find.text('Retry'), findsOneWidget);

    ledger.randomErrorStatus = null;
    ledger.randomPayload = _randomPayload();
    await tester.tap(find.text('Retry'));
    await tester.pumpAndSettle();
    expect(find.text('LEDGER ENTRY · NO. 60'), findsOneWidget);
  });

  testWidgets('an empty shuffle gives a friendly retry snackbar', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger(randomErrorStatus: 404);
    await _pumpLedger(tester, ledger);

    await tester.tap(find.byKey(const ValueKey('random-slip')));
    await tester.pumpAndSettle();
    expect(
      find.text('The ledger has no slips to shuffle yet.'),
      findsOneWidget,
    );
    expect(find.text('Retry'), findsOneWidget);
  });

  testWidgets('the stats strip fits on a narrow phone at large text scale', (
    tester,
  ) async {
    tester.view.physicalSize = const Size(360, 800);
    tester.view.devicePixelRatio = 1;
    addTearDown(tester.view.reset);
    final ledger = _FakeLedger();
    await _pumpLedger(tester, ledger, textScaler: const TextScaler.linear(1.3));

    expect(find.text('LAST 30 DAYS'), findsOneWidget);
    expect(tester.takeException(), isNull);
  });

  testWidgets('person chips come from the persons endpoint', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger();
    await _pumpLedger(tester, ledger);

    final bar = find.byType(PersonFilterBar);
    expect(bar, findsOneWidget);
    expect(
      find.descendant(of: bar, matching: find.text('Everyone')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: bar, matching: find.text('Reception')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: bar, matching: find.text('Concierge')),
      findsOneWidget,
    );
    expect(ledger.requests.any((uri) => uri.path.endsWith('/persons')), isTrue);
  });

  testWidgets('choosing a person re-queries the ledger with the filter', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger();
    final container = await _pumpLedger(tester, ledger);

    await tester.tap(
      find.descendant(
        of: find.byType(PersonFilterBar),
        matching: find.text('Reception'),
      ),
    );
    await tester.pumpAndSettle();

    final filtered = ledger.entriesRequests.last;
    expect(filtered.queryParameters['person'], 'Reception');
    expect(filtered.queryParameters['page'], '1');
    expect(container.read(ledgerProvider).person, 'Reception');
    expect(find.text('1 slip by Reception'), findsOneWidget);
    // Only Reception's slip survives; the Concierge-only word is filtered out
    // of both the feed and the now-filtered latest strip.
    expect(find.text('Van Dyke'), findsWidgets);
    expect(find.text('Vandike'), findsNothing);

    // "Everyone" clears the filter and restores the full feed.
    await tester.tap(
      find.descendant(
        of: find.byType(PersonFilterBar),
        matching: find.text('Everyone'),
      ),
    );
    await tester.pumpAndSettle();
    expect(container.read(ledgerProvider).person, isEmpty);
    expect(find.text('Vandike'), findsWidgets);
  });

  testWidgets('a person with no slips gets a specific empty state', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger(
      personsOverride: const [
        {'person': 'M. van Dijke', 'count': 4},
      ],
    );
    await _pumpLedger(tester, ledger);

    await tester.tap(
      find.descendant(
        of: find.byType(PersonFilterBar),
        matching: find.text('M. van Dijke'),
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('No slips recorded by M. van Dijke yet.'), findsOneWidget);
    expect(find.text('Show everyone'), findsOneWidget);
  });

  testWidgets('a search inside a person filter explains the combination', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger();
    await _pumpLedger(tester, ledger);

    await tester.tap(
      find.descendant(
        of: find.byType(PersonFilterBar),
        matching: find.text('Reception'),
      ),
    );
    await tester.pumpAndSettle();

    await tester.enterText(find.byType(TextField), 'nothing-here');
    await tester.pump(const Duration(milliseconds: 400));
    await tester.pumpAndSettle();

    expect(
      find.text('Nothing filed by Reception matches that search.'),
      findsOneWidget,
    );
    expect(find.text('Clear filters'), findsOneWidget);
  });

  testWidgets('the person picker falls back when /persons is missing', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger()..personsAvailable = false;
    await _pumpLedger(tester, ledger);

    // The chip row is rebuilt from the entries already on screen.
    expect(
      find.descendant(
        of: find.byType(PersonFilterBar),
        matching: find.text('Reception'),
      ),
      findsOneWidget,
    );
    expect(find.text('2 entries on file'), findsOneWidget);
  });

  testWidgets('typing debounces into a server-side search', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger();
    final container = await _pumpLedger(tester, ledger);

    await tester.enterText(find.byType(TextField), 'dyke');
    await tester.pump(const Duration(milliseconds: 200));
    // Not sent before the debounce elapses.
    expect(
      ledger.entriesRequests.where((uri) => uri.queryParameters['q'] == 'dyke'),
      isEmpty,
    );

    await tester.pump(const Duration(milliseconds: 250));
    await tester.pumpAndSettle();
    expect(
      ledger.entriesRequests.where((uri) => uri.queryParameters['q'] == 'dyke'),
      isNotEmpty,
    );
    expect(container.read(ledgerProvider).query, 'dyke');
  });

  testWidgets('the latest slips strip follows a new submission', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger();
    final container = await _pumpLedger(tester, ledger);
    final before = ledger.recentRequests.length;

    ledger.entries.insert(0, {
      'id': 3,
      'word': 'VanDyck',
      'meaning': 'Should read vanDyke',
      'person': 'Front desk',
      'created_at': '2026-11-08T10:00:00Z',
    });
    await container
        .read(ledgerProvider.notifier)
        .acceptCreated(Entry.fromJson(ledger.entries.first));
    await tester.pumpAndSettle();

    expect(ledger.recentRequests.length, greaterThan(before));
    expect(find.text('VanDyck'), findsWidgets);
    expect(container.read(ledgerProvider).items.first.word, 'VanDyck');
  });

  testWidgets('tapping a latest slip opens the entry dossier', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger();
    await _pumpLedger(tester, ledger);

    await tester.tap(
      find.descendant(
        of: find.byType(RecentEntriesStrip),
        matching: find.text('Van Dyke'),
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('LEDGER ENTRY · NO. 1'), findsOneWidget);
    expect(find.text('Attributed to'), findsOneWidget);
    // The dossier shows the full year and the person as a chip.
    expect(find.textContaining('Mar 2026'), findsOneWidget);
    expect(find.byType(PersonChip), findsOneWidget);
  });

  testWidgets('stats renders headline figures and the breakdowns', (
    tester,
  ) async {
    _useTallView(tester);
    final ledger = _FakeLedger(
      statsPayload: {
        'total_entries': 214,
        'unique_words': 63,
        'entries_last_30_days': 9,
        'with_photo': 42,
        'by_year': [
          {'year': 2019, 'count': 3},
          {'year': 2026, 'count': 40},
        ],
        'top_persons': [
          {'person': 'Reception', 'count': 84},
          {'person': 'Concierge', 'count': 31},
        ],
        'first_entry_at': '2019-02-03T00:00:00Z',
        'last_entry_at': '2026-11-07T12:00:00Z',
      },
    );
    await _pumpStats(tester, ledger);

    expect(find.text('214'), findsOneWidget);
    expect(find.text('20%'), findsOneWidget);
    expect(find.text('42 of 214 slips'), findsOneWidget);
    expect(find.text('Running for 7 years, 9 months.'), findsOneWidget);
    expect(find.text('SLIPS PER YEAR'), findsOneWidget);
    expect(find.text('2019–2026'), findsOneWidget);
    expect(find.text('2019'), findsOneWidget);
    expect(find.text('MOST FREQUENT AUTHORS'), findsOneWidget);
    expect(find.text('Reception'), findsOneWidget);
    expect(find.text('84'), findsOneWidget);
    expect(find.text('Nothing counted yet'), findsNothing);
  });

  testWidgets('stats hides breakdowns an older server omits', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger(
      statsPayload: {
        'total_entries': 12,
        'unique_words': 7,
        'entries_last_30_days': 2,
        'first_entry_at': '2024-01-01T00:00:00Z',
        'last_entry_at': '2026-01-01T00:00:00Z',
      },
    );
    await _pumpStats(tester, ledger);

    expect(find.text('12'), findsOneWidget);
    expect(find.text('SLIPS PER YEAR'), findsNothing);
    expect(find.text('MOST FREQUENT AUTHORS'), findsNothing);
    expect(find.text('WITH A PHOTO'), findsNothing);
    expect(find.text('UNIQUE SPELLINGS'), findsOneWidget);
    expect(find.text('Running for 2 years.'), findsOneWidget);
  });

  testWidgets('stats invites a fresh ledger to start', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger(
      statsPayload: {
        'total_entries': 0,
        'unique_words': 0,
        'entries_last_30_days': 0,
      },
    );
    await _pumpStats(tester, ledger);

    expect(find.text('Nothing counted yet'), findsOneWidget);
    expect(find.text('SLIPS PER YEAR'), findsNothing);
    expect(find.text('214'), findsNothing);
  });

  testWidgets('stats pull-to-refresh asks the server again', (tester) async {
    _useTallView(tester);
    final ledger = _FakeLedger(
      statsPayload: {
        'total_entries': 12,
        'unique_words': 7,
        'entries_last_30_days': 2,
      },
    );
    await _pumpStats(tester, ledger);
    final before = ledger.requests
        .where((uri) => uri.path.endsWith('/stats'))
        .length;

    await tester.fling(find.byType(ListView), const Offset(0, 420), 1200);
    await tester.pumpAndSettle();

    final after = ledger.requests
        .where((uri) => uri.path.endsWith('/stats'))
        .length;
    expect(after, greaterThan(before));
  });
}

/// The feed plus the recent strip need room; the default test surface is
/// 800×600, which would push the cards out of the viewport.
void _useTallView(WidgetTester tester) {
  tester.view.physicalSize = const Size(900, 1600);
  tester.view.devicePixelRatio = 1;
  addTearDown(tester.view.reset);
}

Map<String, Object?> _slipPayload() => {
  'date': '2026-03-14',
  'entry': {
    'id': 50,
    'word': 'Slipword',
    'meaning': 'Slipwright',
    'person': 'Reception',
    'created_at': '2026-03-14T09:30:00Z',
  },
};

Map<String, Object?> _randomPayload() => {
  'id': 60,
  'word': 'Randy',
  'meaning': 'Random',
  'person': 'Concierge',
  'created_at': '2026-03-14T09:30:00Z',
};

Future<ProviderContainer> _pumpLedger(
  WidgetTester tester,
  _FakeLedger ledger, {
  bool settle = true,
  TextScaler? textScaler,
}) async {
  return _pumpScreen(
    tester,
    ledger,
    const LedgerScreen(),
    settle: settle,
    textScaler: textScaler,
  );
}

Future<ProviderContainer> _pumpStats(
  WidgetTester tester,
  _FakeLedger ledger,
) async {
  return _pumpScreen(tester, ledger, const StatsScreen());
}

Future<ProviderContainer> _pumpScreen(
  WidgetTester tester,
  _FakeLedger ledger,
  Widget home, {
  bool settle = true,
  TextScaler? textScaler,
}) async {
  final client = ApiClient(
    serverUrl: 'https://ledger.example.com',
    client: MockClient(ledger.handle),
  );
  final container = ProviderContainer(
    overrides: [apiClientProvider.overrideWithValue(client)],
  );
  addTearDown(container.dispose);

  await tester.pumpWidget(
    UncontrolledProviderScope(
      container: container,
      child: MaterialApp(
        theme: VandykeTheme.light(),
        builder: textScaler == null
            ? null
            : (context, child) => MediaQuery(
                data: MediaQuery.of(context).copyWith(textScaler: textScaler),
                child: child!,
              ),
        home: home,
      ),
    ),
  );
  if (settle) {
    await tester.pumpAndSettle();
  }
  return container;
}

/// An in-memory stand-in for the ledger API: filtering, pagination, person
/// counts, and the optional `/persons` endpoint all behave like the server.
class _FakeLedger {
  _FakeLedger({
    List<Map<String, Object?>>? entries,
    this.personsOverride,
    this.statsPayload,
    this.slipPayload,
    this.slipErrorStatus,
    this.slipGate,
    this.randomPayload,
    this.randomErrorStatus,
    this.randomGate,
  }) : entries =
           entries ??
           [
             {
               'id': 1,
               'word': 'Van Dyke',
               'meaning': 'Should read vanDyke',
               'person': 'Reception',
               'created_at': '2026-03-14T09:30:00Z',
             },
             {
               'id': 2,
               'word': 'Vandike',
               'meaning': 'Should read vanDyke',
               'person': 'Concierge',
               'created_at': '2026-03-01T11:00:00Z',
             },
           ];

  final List<Map<String, Object?>> entries;
  final List<Map<String, Object?>>? personsOverride;

  /// When set, `/stats` answers with exactly this payload (used to exercise
  /// newer and older server shapes).
  final Map<String, Object?>? statsPayload;

  /// Optional `/slip` response; when null the fake answers 404 (empty ledger).
  Map<String, Object?>? slipPayload;
  int? slipErrorStatus;
  Completer<void>? slipGate;

  /// Optional `/random` response; when null the fake answers 404.
  Map<String, Object?>? randomPayload;
  int? randomErrorStatus;
  Completer<void>? randomGate;

  final List<Uri> requests = [];
  int randomRequests = 0;
  bool personsAvailable = true;

  List<Uri> get entriesRequests =>
      requests.where((uri) => uri.path.endsWith('/entries')).toList();

  List<Uri> get recentRequests => entriesRequests
      .where((uri) => uri.queryParameters['per_page'] == '5')
      .toList();

  Future<http.Response> handle(http.Request request) async {
    requests.add(request.url);
    final path = request.url.path;
    if (path.endsWith('/stats')) return _stats();
    if (path.endsWith('/persons')) return _persons();
    if (path.endsWith('/slip')) return await _slip();
    if (path.endsWith('/random')) return await _random();
    return _entries(request.url);
  }

  Future<http.Response> _slip() async {
    final gate = slipGate;
    if (gate != null) await gate.future;
    final status = slipErrorStatus;
    if (status != null) {
      return _json({
        'error': {'code': 'error', 'message': 'slip failed'},
      }, status);
    }
    final payload = slipPayload;
    if (payload == null) {
      return _json({
        'error': {'code': 'not_found', 'message': 'no slip today'},
      }, 404);
    }
    return _json(payload);
  }

  Future<http.Response> _random() async {
    randomRequests++;
    final gate = randomGate;
    if (gate != null) await gate.future;
    final status = randomErrorStatus;
    if (status != null) {
      return _json({
        'error': {'code': 'error', 'message': 'random failed'},
      }, status);
    }
    final payload = randomPayload;
    if (payload == null) {
      return _json({
        'error': {'code': 'not_found', 'message': 'no entries'},
      }, 404);
    }
    return _json(payload);
  }

  http.Response _stats() {
    final payload = statsPayload;
    if (payload != null) return _json(payload);
    final words = entries.map((item) => '${item['word']}').toSet();
    return _json({
      'total_entries': entries.length,
      'unique_words': words.length,
      'entries_last_30_days': entries.length,
      'first_entry_at': '2026-03-01T00:00:00Z',
      'last_entry_at': entries.isEmpty ? null : entries.first['created_at'],
    });
  }

  http.Response _persons() {
    if (!personsAvailable) {
      return _json({
        'error': {'code': 'not_found', 'message': 'no such route'},
      }, 404);
    }
    if (personsOverride != null) {
      return _json({
        'items': personsOverride,
        'total': personsOverride!.length,
      });
    }
    final counts = <String, Map<String, Object?>>{};
    for (final entry in entries) {
      final person = '${entry['person'] ?? ''}'.trim();
      if (person.isEmpty) continue;
      final key = person.toLowerCase();
      counts[key] = {
        'person': counts[key]?['person'] ?? person,
        'count': ((counts[key]?['count'] as int?) ?? 0) + 1,
      };
    }
    final items = counts.values.toList()
      ..sort(
        (a, b) => '${a['person']}'.toLowerCase().compareTo(
          '${b['person']}'.toLowerCase(),
        ),
      );
    return _json({'items': items, 'total': items.length});
  }

  http.Response _entries(Uri uri) {
    final query = (uri.queryParameters['q'] ?? '').toLowerCase().trim();
    final person = (uri.queryParameters['person'] ?? '').toLowerCase().trim();
    final matches = entries.where((item) {
      final word = '${item['word']}'.toLowerCase();
      final owner = '${item['person'] ?? ''}'.toLowerCase();
      if (query.isNotEmpty && !word.contains(query)) return false;
      if (person.isNotEmpty && owner != person) return false;
      return true;
    }).toList();

    if (uri.queryParameters['sort'] == 'word') {
      matches.sort(
        (a, b) => '${a['word']}'.toLowerCase().compareTo(
          '${b['word']}'.toLowerCase(),
        ),
      );
    } else {
      matches.sort(
        (a, b) => '${b['created_at']}'.compareTo('${a['created_at']}'),
      );
    }

    final perPage = int.tryParse(uri.queryParameters['per_page'] ?? '') ?? 25;
    final page = int.tryParse(uri.queryParameters['page'] ?? '') ?? 1;
    final start = (page - 1) * perPage;
    final items = start >= matches.length
        ? const <Map<String, Object?>>[]
        : matches.skip(start).take(perPage).toList();
    return _json({
      'items': items,
      'total': matches.length,
      'page': page,
      'per_page': perPage,
      'pages': matches.isEmpty ? 0 : (matches.length / perPage).ceil(),
    });
  }

  http.Response _json(Object payload, [int status = 200]) {
    return http.Response(
      jsonEncode(payload),
      status,
      headers: {'content-type': 'application/json'},
    );
  }
}

class _FakeStorage extends AppStorage {
  @override
  Future<String?> readServer() async => null;

  @override
  Future<String> readTheme() async => 'system';
}
