import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_riverpod/flutter_riverpod.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:http/http.dart' as http;
import 'package:http/testing.dart';
import 'package:image_picker/image_picker.dart';
import 'package:vandyke/src/api/api_client.dart';
import 'package:vandyke/src/api/models.dart';
import 'package:vandyke/src/photo.dart';
import 'package:vandyke/src/providers.dart';
import 'package:vandyke/src/share.dart';
import 'package:vandyke/src/theme/vandyke_theme.dart';
import 'package:vandyke/src/widgets/entry_detail_sheet.dart';
import 'package:vandyke/src/widgets/log_misspelling_sheet.dart';

/// A 1x1 PNG, enough for the preview to decode inside a widget test.
const _pngPixel =
    'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQ'
    'DwAEhQGAhKmMIQAAAABJRU5ErkJggg==';

const _previewKey = ValueKey('photo-attachment-preview');

Future<ProviderContainer> _pumpSheet(
  WidgetTester tester,
  Widget child, {
  PhotoPicker? picker,
  CameraPermissionRequest? cameraPermission,
  PhotoSaver? saver,
  PhotoBytesSaver? bytesSaver,
  UrlSharer? sharer,
  ApiClient? client,
}) async {
  final api =
      client ??
      ApiClient(
        serverUrl: 'https://ledger.example.com',
        client: MockClient((_) async => http.Response('{}', 200)),
      );
  final container = ProviderContainer(
    overrides: [
      apiClientProvider.overrideWithValue(api),
      if (picker != null) photoPickerProvider.overrideWithValue(picker),
      if (cameraPermission != null)
        cameraPermissionProvider.overrideWithValue(cameraPermission),
      if (saver != null) photoSaverProvider.overrideWithValue(saver),
      if (bytesSaver != null)
        photoBytesSaverProvider.overrideWithValue(bytesSaver),
      if (sharer != null) urlSharerProvider.overrideWithValue(sharer),
    ],
  );
  addTearDown(container.dispose);
  await tester.pumpWidget(
    UncontrolledProviderScope(
      container: container,
      child: MaterialApp(
        theme: VandykeTheme.light(),
        home: Scaffold(body: child),
      ),
    ),
  );
  await tester.pumpAndSettle();
  return container;
}

void main() {
  late Directory dir;
  late File photoFile;

  setUp(() async {
    dir = await Directory.systemTemp.createTemp('vandyke_photo_');
    photoFile = File('${dir.path}/evidence.png')
      ..writeAsBytesSync(base64Decode(_pngPixel));
  });

  tearDown(() async {
    if (dir.existsSync()) await dir.delete(recursive: true);
  });

  testWidgets('attaching a gallery photo previews it and removal clears it', (
    tester,
  ) async {
    await _pumpSheet(
      tester,
      const LogMisspellingSheet(),
      picker: (source) async => XFile(photoFile.path),
    );

    expect(find.byKey(_previewKey), findsNothing);

    await tester.tap(find.byKey(const ValueKey('photo-gallery')));
    await tester.pumpAndSettle();

    expect(find.byKey(_previewKey), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey('photo-remove')));
    await tester.pumpAndSettle();

    expect(find.byKey(_previewKey), findsNothing);
    // The sheet returns to a text-only submission.
    expect(find.text('PHOTO EVIDENCE (OPTIONAL)'), findsOneWidget);
    expect(find.text('Log a new misspelling'), findsOneWidget);
  });

  testWidgets('a cancelled picker leaves the sheet text-only', (tester) async {
    await _pumpSheet(
      tester,
      const LogMisspellingSheet(),
      picker: (source) async => null,
    );

    await tester.tap(find.byKey(const ValueKey('photo-gallery')));
    await tester.pumpAndSettle();

    expect(find.byKey(_previewKey), findsNothing);
    expect(find.text('PHOTO EVIDENCE (OPTIONAL)'), findsOneWidget);
  });

  testWidgets('a camera capture is saved to the device gallery', (
    tester,
  ) async {
    final saved = <String>[];
    await _pumpSheet(
      tester,
      const LogMisspellingSheet(),
      cameraPermission: () async => true,
      picker: (source) async => XFile(photoFile.path),
      saver: (path) async => saved.add(path),
    );

    await tester.tap(find.byKey(const ValueKey('photo-camera')));
    await tester.pumpAndSettle();

    expect(saved, [photoFile.path]);
    expect(find.byKey(_previewKey), findsOneWidget);
  });

  testWidgets('a gallery pick is not saved back to the gallery', (
    tester,
  ) async {
    var saves = 0;
    await _pumpSheet(
      tester,
      const LogMisspellingSheet(),
      picker: (source) async => XFile(photoFile.path),
      saver: (path) async => saves++,
    );

    await tester.tap(find.byKey(const ValueKey('photo-gallery')));
    await tester.pumpAndSettle();

    expect(saves, 0);
    expect(find.byKey(_previewKey), findsOneWidget);
  });

  testWidgets('a failed gallery save still attaches the captured photo', (
    tester,
  ) async {
    await _pumpSheet(
      tester,
      const LogMisspellingSheet(),
      cameraPermission: () async => true,
      picker: (source) async => XFile(photoFile.path),
      saver: (path) async => throw Exception('gallery denied'),
    );

    await tester.tap(find.byKey(const ValueKey('photo-camera')));
    await tester.pumpAndSettle();

    expect(find.byKey(_previewKey), findsOneWidget);
    expect(find.textContaining('Could not save the photo'), findsOneWidget);
  });

  testWidgets('a denied camera permission explains itself and keeps state', (
    tester,
  ) async {
    await _pumpSheet(
      tester,
      const LogMisspellingSheet(),
      cameraPermission: () async => false,
      picker: (source) async =>
          fail('the picker must not open without permission'),
    );

    await tester.enterText(find.byType(TextFormField).first, 'Vandyck');
    await tester.tap(find.byKey(const ValueKey('photo-camera')));
    await tester.pumpAndSettle();

    expect(find.byKey(_previewKey), findsNothing);
    expect(find.textContaining('Camera access is off'), findsOneWidget);
    expect(find.text('Vandyck'), findsOneWidget);
  });

  testWidgets('the detail sheet shares the entry permalink', (tester) async {
    String? shared;
    String? sharedSubject;
    final entry = Entry.fromJson({
      'id': 42,
      'word': 'Van Dike',
      'meaning': 'Should be vanDyke',
      'person': 'Reception',
      'created_at': '2026-11-08T10:00:00Z',
    });
    await _pumpSheet(
      tester,
      EntryDetailSheet(entry: entry),
      sharer: (String url, {String subject = ''}) async {
        shared = url;
        sharedSubject = subject;
      },
    );

    await tester.tap(find.byKey(const ValueKey('entry-share')));
    await tester.pumpAndSettle();

    expect(shared, 'https://ledger.example.com/e/42');
    expect(sharedSubject, contains('42'));
  });

  Entry entryWithPhoto() => Entry.fromJson({
    'id': 42,
    'word': 'Van Dike',
    'meaning': 'Should be vanDyke',
    'person': 'Reception',
    'photo_url': '/api/v1/entries/42/photo',
    'created_at': '2026-11-08T10:00:00Z',
  });

  testWidgets('the save-photo action only appears when an entry has a photo', (
    tester,
  ) async {
    final plain = Entry.fromJson({
      'id': 41,
      'word': 'Van Dike',
      'meaning': 'Should be vanDyke',
      'created_at': '2026-11-08T10:00:00Z',
    });
    await _pumpSheet(tester, EntryDetailSheet(entry: plain));
    expect(find.byKey(const ValueKey('entry-save-photo')), findsNothing);

    // Clear the tree so the sheet state is rebuilt for the photo entry.
    await tester.pumpWidget(const SizedBox.shrink());
    await _pumpSheet(tester, EntryDetailSheet(entry: entryWithPhoto()));
    expect(find.byKey(const ValueKey('entry-save-photo')), findsOneWidget);
    expect(find.byKey(const ValueKey('entry-share')), findsOneWidget);
  });

  testWidgets('the detail sheet saves the entry photo to the device gallery', (
    tester,
  ) async {
    final requested = <Uri>[];
    final photoBytes = base64Decode(_pngPixel);
    final saved = <({Uint8List bytes, String name})>[];
    final client = MockClient((request) async {
      requested.add(request.url);
      return http.Response.bytes(
        photoBytes,
        200,
        headers: {'content-type': 'image/png'},
      );
    });

    await http.runWithClient(() async {
      await _pumpSheet(
        tester,
        EntryDetailSheet(entry: entryWithPhoto()),
        bytesSaver: (bytes, {required name}) async =>
            saved.add((bytes: bytes, name: name)),
      );

      await tester.tap(find.byKey(const ValueKey('entry-save-photo')));
      await tester.pumpAndSettle();
    }, () => client);

    expect(requested, [
      Uri.parse('https://ledger.example.com/api/v1/entries/42/photo?size=display'),
    ]);
    expect(saved, hasLength(1));
    expect(saved.single.name, 'vandyke_42');
    expect(saved.single.bytes, photoBytes);
    expect(find.text('Photo saved to your device gallery.'), findsOneWidget);
    // The sheet stays open on the entry.
    expect(find.text('Van Dike'), findsOneWidget);
  });

  testWidgets('a failed photo download reports failure and keeps the sheet', (
    tester,
  ) async {
    var saves = 0;
    final client = MockClient(
      (_) async => http.Response('no such photo', 404),
    );

    await http.runWithClient(() async {
      await _pumpSheet(
        tester,
        EntryDetailSheet(entry: entryWithPhoto()),
        bytesSaver: (bytes, {required name}) async => saves++,
      );

      await tester.tap(find.byKey(const ValueKey('entry-save-photo')));
      await tester.pumpAndSettle();
    }, () => client);

    expect(saves, 0);
    expect(
      find.text('Could not save the photo to your device. Please try again.'),
      findsOneWidget,
    );
    expect(find.text('Van Dike'), findsOneWidget);
  });

  testWidgets('a failed gallery save reports failure and keeps the sheet', (
    tester,
  ) async {
    final client = MockClient(
      (_) async => http.Response.bytes(base64Decode(_pngPixel), 200),
    );

    await http.runWithClient(() async {
      await _pumpSheet(
        tester,
        EntryDetailSheet(entry: entryWithPhoto()),
        bytesSaver: (bytes, {required name}) async =>
            throw Exception('gallery denied'),
      );

      await tester.tap(find.byKey(const ValueKey('entry-save-photo')));
      await tester.pumpAndSettle();
    }, () => client);

    expect(
      find.text('Could not save the photo to your device. Please try again.'),
      findsOneWidget,
    );
    expect(find.text('Van Dike'), findsOneWidget);
  });

  testWidgets('the detail sheet resolves a linked id by request', (
    tester,
  ) async {
    final requested = <Uri>[];
    final client = ApiClient(
      serverUrl: 'https://ledger.example.com',
      client: MockClient((request) async {
        requested.add(request.url);
        return http.Response(
          jsonEncode({
            'id': 77,
            'word': 'Vandyke',
            'meaning': 'Should be vanDyke',
            'created_at': '2026-11-08T10:00:00Z',
          }),
          200,
          headers: {'content-type': 'application/json'},
        );
      }),
    );
    await _pumpSheet(
      tester,
      const EntryDetailSheet(entryId: 77),
      client: client,
    );

    expect(requested.single.path, '/api/v1/entries/77');
    expect(find.text('Vandyke'), findsOneWidget);
    expect(find.text('LEDGER ENTRY · NO. 77'), findsOneWidget);
  });

  testWidgets('the detail sheet shows a not-found message on 404', (
    tester,
  ) async {
    final client = ApiClient(
      serverUrl: 'https://ledger.example.com',
      client: MockClient(
        (_) async => http.Response(
          jsonEncode({
            'error': {'code': 'not_found', 'message': 'no such entry'},
          }),
          404,
        ),
      ),
    );
    await _pumpSheet(
      tester,
      const EntryDetailSheet(entryId: 999),
      client: client,
    );

    expect(find.text('That ledger entry could not be found.'), findsOneWidget);
    expect(find.text('Try again'), findsNothing);
  });

  test(
    'AndroidManifest allows saving captures to the gallery on API <= 29',
    () {
      final manifest = File('android/app/src/main/AndroidManifest.xml')
          .readAsStringSync();
      expect(
        manifest,
        contains(
          'android:name="android.permission.WRITE_EXTERNAL_STORAGE" '
          'android:maxSdkVersion="29"',
        ),
      );
    },
  );
}
