// Mock expo vector icons to prevent asynchronous font loading state updates during tests
jest.mock('@expo/vector-icons', () => {
  const React = require('react');
  const { View } = require('react-native');
  const makeIcon = (name) => {
    const Icon = React.forwardRef(function Icon(props, ref) {
      return <View ref={ref} {...props} />;
    });
    Icon.displayName = name;
    return Icon;
  };
  return {
    Ionicons: makeIcon('Ionicons'),
    Feather: makeIcon('Feather'),
  };
});
// waitFor/findBy wait 1s by default. Heavy screens (transfer confirm, KYC capture) render slowly when the
// whole suite runs in parallel, which made them fail on timing alone; a longer ceiling changes nothing
// when the assertion passes and only delays the report of a real failure.
const { configure } = require('@testing-library/react-native');
configure({ asyncUtilTimeout: 8000 });
